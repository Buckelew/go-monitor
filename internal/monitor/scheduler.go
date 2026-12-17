package monitor

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buckelew/go-monitor/internal/database"
	"github.com/buckelew/go-monitor/internal/hub"
)

const (
	minTickInterval  = 100 * time.Millisecond // floor regardless of proxy count
	defaultInterval  = 3 * time.Second        // when platform has 0 proxies
	minCycleTime     = 1 * time.Second        // no task runs more often than this
	proxyRefreshFreq = 30 * time.Second       // how often to re-query proxy count

	// Each task finds its own pace: it starts at pollStart, checks a little
	// faster after every success, and halves its pace when the store answers
	// 429 (rate limited). This settles near the fastest pace each store
	// allows, with about 4% of checks rate limited.
	pollStart   = 3 * time.Second
	pollMax     = time.Minute
	pollSpeedUp = 0.97 // interval multiplier after a success
	pollSlowDn  = 2.0  // interval multiplier after a 429

	backoffBase     = 2 * time.Second // wait after the first error in a row
	backoffCap      = 2 * time.Minute // most a failing task waits between runs
	deadPageBackoff = time.Hour       // most a 404/410 page waits between rechecks
)

// isRateLimited reports whether err is the store answering 429.
func isRateLimited(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == 429
}

// nextInterval is a task's check interval after a run: slower after a 429,
// a little faster after a success, kept between minCycleTime and pollMax.
// Other errors leave it unchanged (they use backoffDelay instead).
func nextInterval(current time.Duration, err error) time.Duration {
	if current <= 0 {
		current = pollStart
	}
	next := current
	switch {
	case err == nil:
		next = time.Duration(float64(current) * pollSpeedUp)
	case isRateLimited(err):
		next = time.Duration(float64(current) * pollSlowDn)
	}
	if next < minCycleTime {
		next = minCycleTime
	}
	if next > pollMax {
		next = pollMax
	}
	return next
}

// backoffDelay is how long a task waits after its fails-th error in a row:
// doubling from 2s, capped at 2 minutes, or 1 hour for a page that is gone.
func backoffDelay(fails int, err error) time.Duration {
	limit := backoffCap
	var se *StatusError
	if errors.As(err, &se) && (se.Code == 404 || se.Code == 410) {
		limit = deadPageBackoff
	}
	if fails < 1 {
		fails = 1
	}
	if fails > 20 {
		return limit
	}
	d := backoffBase << (fails - 1)
	if d > limit {
		return limit
	}
	return d
}

type Scheduler struct {
	mu      sync.Mutex
	runners map[Platform]*platformRunner
	queries database.Queries
	hub     *hub.Hub
	wg      sync.WaitGroup
	addCh   chan Task

	// lastSuccess and lastAttempt are the unix nano times of the newest
	// successful run and of the newest finished run (success or error), read
	// by the health check.
	lastSuccess atomic.Int64
	lastAttempt atomic.Int64
}

// LastAttempt returns when any task last finished a run, successful or not
// (zero if none yet). It shows the scheduler is alive even when every store
// is blocking it.
func (s *Scheduler) LastAttempt() time.Time {
	n := s.lastAttempt.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// LastSuccess returns when any task last completed a run (zero if none yet).
func (s *Scheduler) LastSuccess() time.Time {
	n := s.lastSuccess.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func NewScheduler(queries *database.Queries, hub *hub.Hub) *Scheduler {
	return &Scheduler{
		runners: make(map[Platform]*platformRunner),
		queries: *queries,
		hub:     hub,
		addCh:   make(chan Task, 64),
	}
}

// Start launches platform runners for initial tasks and blocks until ctx is
// cancelled. New tasks arriving via AddTask are routed to the correct runner.
func (s *Scheduler) Start(ctx context.Context, initialTasks []Task) {
	byPlatform := make(map[Platform][]Task)
	for _, t := range initialTasks {
		byPlatform[t.Platform()] = append(byPlatform[t.Platform()], t)
	}

	s.mu.Lock()
	for p, tasks := range byPlatform {
		r := s.newRunner(p, tasks)
		s.runners[p] = r
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			r.run(ctx)
		}()
	}
	s.mu.Unlock()

	// Retention: delete task_runs older than 3 days, every hour.
	go s.runRetention(ctx)

	for {
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return
		case task := <-s.addCh:
			s.routeTask(ctx, task)
		}
	}
}

// AddTask adds a task to the running scheduler. Safe for concurrent use.
func (s *Scheduler) AddTask(ctx context.Context, task Task) {
	select {
	case s.addCh <- task:
	case <-ctx.Done():
	}
}

func (s *Scheduler) routeTask(ctx context.Context, task Task) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p := task.Platform()
	if r, ok := s.runners[p]; ok {
		r.addTask(task)
		return
	}

	r := s.newRunner(p, []Task{task})
	s.runners[p] = r
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		r.run(ctx)
	}()
}

func (s *Scheduler) newRunner(p Platform, tasks []Task) *platformRunner {
	return &platformRunner{
		platform:    p,
		tasks:       tasks,
		lastRun:     make(map[int32]time.Time),
		notFirst:    make(map[int32]bool),
		fails:       make(map[int32]int),
		interval:    make(map[int32]time.Duration),
		notBefore:   make(map[int32]time.Time),
		inFlight:    make(map[int32]bool),
		lastSuccess: &s.lastSuccess,
		lastAttempt: &s.lastAttempt,
		sem:         make(chan struct{}, 1), // sized once in run() after first proxy count
		queries:     s.queries,
		hub:         s.hub,
		wg:          &s.wg,
	}
}

// platformRunner drives round-robin execution for a single platform.
type platformRunner struct {
	platform    Platform
	mu          sync.RWMutex
	tasks       []Task
	cursor      int
	lastRun     map[int32]time.Time
	notFirst    map[int32]bool          // cached: true once a task has completed at least one run
	fails       map[int32]int           // consecutive errors per task
	interval    map[int32]time.Duration // each task's current check interval (see nextInterval)
	notBefore   map[int32]time.Time     // a failing task does not run again before this
	inFlight    map[int32]bool          // tasks with a run in progress; never dispatched twice
	lastSuccess *atomic.Int64
	lastAttempt *atomic.Int64
	proxyCount  int64
	ticker      *time.Ticker
	sem         chan struct{}
	queries     database.Queries
	hub         *hub.Hub
	wg          *sync.WaitGroup
}

func (r *platformRunner) addTask(task Task) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.tasks {
		if t.ID() == task.ID() {
			return
		}
	}
	r.tasks = append(r.tasks, task)
}

func (r *platformRunner) tickInterval() time.Duration {
	r.mu.RLock()
	pc := r.proxyCount
	r.mu.RUnlock()

	if pc <= 0 {
		return defaultInterval
	}
	d := time.Duration(float64(time.Second) / float64(pc))
	if d < minTickInterval {
		return minTickInterval
	}
	return d
}

func (r *platformRunner) refreshProxyCount(ctx context.Context) {
	count, err := r.queries.CountProxiesByPlatform(ctx, string(r.platform))
	if err != nil {
		log.Printf("[%s] failed to refresh proxy count: %v", r.platform, err)
		return
	}
	r.mu.Lock()
	r.proxyCount = count
	r.mu.Unlock()
}

func (r *platformRunner) run(ctx context.Context) {
	r.refreshProxyCount(ctx)

	// Size the semaphore once. Cap at the number of tasks to avoid running
	// more goroutines than tasks (each holds parsed product data in memory).
	pc := r.proxyCount
	if pc < 1 {
		pc = 1
	}
	maxConcurrent := int64(len(r.tasks))
	if maxConcurrent > 50 {
		maxConcurrent = 50
	}
	if pc > maxConcurrent {
		pc = maxConcurrent
	}
	r.sem = make(chan struct{}, pc)

	interval := r.tickInterval()
	r.ticker = time.NewTicker(interval)
	defer r.ticker.Stop()

	proxyRefresh := time.NewTicker(proxyRefreshFreq)
	defer proxyRefresh.Stop()

	log.Printf("[%s] runner started: %d tasks, %d proxies, tick=%v",
		r.platform, len(r.tasks), r.proxyCount, interval)

	// Immediate first execution
	r.tick(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-r.ticker.C:
			r.tick(ctx)
		case <-proxyRefresh.C:
			old := r.tickInterval()
			r.refreshProxyCount(ctx)
			if nw := r.tickInterval(); nw != old {
				r.ticker.Reset(nw)
				log.Printf("[%s] tick interval: %v -> %v (%d proxies)",
					r.platform, old, nw, r.proxyCount)
			}
		}
	}
}

// tick finds the next eligible task and fires it in a goroutine.
func (r *platformRunner) tick(ctx context.Context) {
	// Take a slot before picking a task, so a full semaphore does not use up
	// a task's turn.
	select {
	case r.sem <- struct{}{}:
	default:
		return // all slots busy
	}

	task := r.nextEligible()
	if task == nil {
		<-r.sem
		return
	}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() { <-r.sem }()
		r.executeTask(ctx, task)
	}()
}

// nextEligible advances the cursor to find a task that hasn't run within
// minCycleTime. Returns nil if all tasks ran recently.
func (r *platformRunner) nextEligible() Task {
	r.mu.Lock()
	defer r.mu.Unlock()

	n := len(r.tasks)
	for attempts := 0; attempts < n; attempts++ {
		idx := r.cursor % n
		task := r.tasks[idx]
		r.cursor = (idx + 1) % n

		if r.inFlight[task.ID()] || time.Now().Before(r.notBefore[task.ID()]) {
			continue
		}
		if time.Since(r.lastRun[task.ID()]) >= r.intervalFor(task.ID()) {
			r.lastRun[task.ID()] = time.Now()
			r.inFlight[task.ID()] = true
			return task
		}
	}
	return nil
}

func (r *platformRunner) executeTask(ctx context.Context, task Task) {
	startedAt := time.Now()
	result, err := task.Run(ctx)
	wait, isFirst := r.recordResult(task.ID(), err)
	if err != nil {
		log.Printf("[task %d] run failed: %v (retrying in %v)", task.ID(), err, wait)
		r.insertTaskRun(ctx, task.ID(), startedAt, "error", err.Error(), nil)
		return
	}

	r.insertTaskRun(ctx, task.ID(), startedAt, "completed", "", result.Meta)

	if !isFirst && len(result.Events) > 0 {
		for _, event := range result.Events {
			log.Printf("[task %d] %s: %s", task.ID(), event.Type, event.Item.Title)
			r.hub.Publish(hub.Event{TaskID: task.ID(), Data: event})
		}
	}
}

// recordResult ends a task's run: it frees the task for dispatch and updates
// its error streak. After an error the task waits backoffDelay before it can
// run again; a success clears the streak. Returns the wait (zero on success)
// and whether this was the task's first successful run.
// intervalFor returns a task's check interval. Callers hold r.mu.
func (r *platformRunner) intervalFor(taskID int32) time.Duration {
	if d, ok := r.interval[taskID]; ok {
		return d
	}
	return pollStart
}

func (r *platformRunner) recordResult(taskID int32, err error) (time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.inFlight, taskID)
	r.lastAttempt.Store(time.Now().UnixNano())
	r.interval[taskID] = nextInterval(r.intervalFor(taskID), err)
	if isRateLimited(err) {
		// Not a failure: the task just checks less often from now on.
		return r.interval[taskID], false
	}
	if err != nil {
		r.fails[taskID]++
		wait := backoffDelay(r.fails[taskID], err)
		r.notBefore[taskID] = time.Now().Add(wait)
		return wait, false
	}
	delete(r.fails, taskID)
	delete(r.notBefore, taskID)
	r.lastSuccess.Store(time.Now().UnixNano())
	isFirst := !r.notFirst[taskID]
	r.notFirst[taskID] = true
	return 0, isFirst
}

func (r *platformRunner) insertTaskRun(ctx context.Context, taskID int32, startedAt time.Time, status string, errMsg string, meta *FetchMeta) {
	params := database.InsertCompletedTaskRunParams{
		TaskID:    taskID,
		StartedAt: startedAt,
		Status:    status,
	}
	if errMsg != "" {
		params.ErrorMessage = sql.NullString{String: errMsg, Valid: true}
	}
	if meta != nil {
		params.StatusCode = sql.NullInt16{Int16: int16(meta.StatusCode), Valid: meta.StatusCode != 0}
		params.ResponseTimeMs = sql.NullInt32{Int32: int32(meta.Duration.Milliseconds()), Valid: true}
		if meta.CacheStatus != "" {
			params.CacheStatus = sql.NullString{String: meta.CacheStatus, Valid: true}
		}
	}
	if err := r.queries.InsertCompletedTaskRun(ctx, params); err != nil {
		log.Printf("[task %d] failed to insert task run: %v", taskID, err)
	}
}

const (
	retentionInterval = 1 * time.Hour
	retentionAge      = 3 * 24 * time.Hour // keep 3 days of task_runs
	retentionBatch    = 1000
)

// runRetention periodically deletes task_runs older than retentionAge.
func (s *Scheduler) runRetention(ctx context.Context) {
	ticker := time.NewTicker(retentionInterval)
	defer ticker.Stop()

	// Run once at startup to clean up existing backlog.
	s.deleteOldTaskRuns(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.deleteOldTaskRuns(ctx)
		}
	}
}

func (s *Scheduler) deleteOldTaskRuns(ctx context.Context) {
	cutoff := time.Now().Add(-retentionAge)
	var total int64
	for {
		deleted, err := s.queries.DeleteTaskRunsBefore(ctx, database.DeleteTaskRunsBeforeParams{
			CompletedAt: sql.NullTime{Time: cutoff, Valid: true},
			Limit:       retentionBatch,
		})
		if err != nil {
			log.Printf("[retention] failed to delete old task runs: %v", err)
			return
		}
		total += deleted
		if deleted < retentionBatch {
			break
		}
	}
	if total > 0 {
		log.Printf("[retention] deleted %d task runs older than %v", total, retentionAge)
	}
}

// ShouldNotify determines whether a subscription should receive a given event.
//
// Event routing matrix:
//
//	Mode      | new_product | restock | delisted
//	----------+-------------+---------+---------
//	"all"     |     yes     |   yes   |   yes      (store-level, all events)
//	"new"     |     yes     |   no    |   no       (store-level, new listings only)
//	"restock" |  in stock*  |   yes   |   yes      (product-level, item_id must match)
//
// * A product subscription's item can first appear as a new product (it was
// subscribed to before the store listed it); that alerts only if it is in stock.
func ShouldNotify(sub database.TaskSubscription, event ItemEvent) bool {
	switch sub.Mode {
	case "all":
		return true
	case "new":
		return event.Type == EventNewProduct
	case "restock":
		matches := event.Type == EventRestock || event.Type == EventDelisted ||
			(event.Type == EventNewProduct && event.Item.InStock)
		return matches && sub.ItemID.Valid && event.ItemID == sub.ItemID.Int32
	default:
		return false
	}
}
