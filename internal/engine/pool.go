package engine

import (
	"context"
	"sync"

	"scraper-kit/internal/domain"
)

// TaskHandler processes one task and returns any discovered follow-up tasks.
// Returning abort=true signals the pool to stop accepting/running remaining tasks (e.g. circuit breaker open).
type TaskHandler func(ctx context.Context, task domain.Task) (next []domain.Task, abort bool)

// Pool executes dynamic scraping tasks concurrently with deduplication and max-task bounds.
type Pool struct {
	workers  int
	maxTasks int

	mu        sync.Mutex
	cond      *sync.Cond
	queue     []domain.Task
	seen      map[string]struct{}
	scheduled int
	inFlight  int
	aborted   bool
	closed    bool
}

// NewPool creates a worker pool. maxTasks <= 0 means unlimited.
func NewPool(workers, maxTasks int) *Pool {
	if workers <= 0 {
		workers = 1
	}
	p := &Pool{
		workers:  workers,
		maxTasks: maxTasks,
		seen:     make(map[string]struct{}),
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// Enqueue adds deduplicated tasks to the pool queue without blocking callers.
func (p *Pool) Enqueue(tasks ...domain.Task) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.aborted || p.closed {
		return 0
	}

	added := 0
	for _, t := range tasks {
		if p.maxTasks > 0 && p.scheduled >= p.maxTasks {
			break
		}
		key := t.Key
		if key == "" {
			key = t.Source + ":" + string(t.Type) + ":" + t.Request.URL
			t.Key = key
		}
		if _, exists := p.seen[key]; exists {
			continue
		}
		p.seen[key] = struct{}{}
		p.queue = append(p.queue, t)
		p.scheduled++
		added++
	}
	if added > 0 {
		p.cond.Broadcast()
	}
	return added
}

// Run starts workers and blocks until all tasks (including dynamically enqueued ones) finish,
// ctx is cancelled, or a handler requests an abort.
func (p *Pool) Run(ctx context.Context, seed []domain.Task, handler TaskHandler) {
	p.Enqueue(seed...)

	// Wake waiting workers if context is cancelled.
	stopWake := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		p.aborted = true
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	defer stopWake()

	var wg sync.WaitGroup
	for i := 0; i < p.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				task, ok := p.pop(ctx)
				if !ok {
					return
				}

				next, abort := handler(ctx, task)

				p.mu.Lock()
				p.inFlight--
				if abort {
					p.aborted = true
					p.queue = nil
				}
				p.mu.Unlock()

				if !abort && len(next) > 0 {
					p.Enqueue(next...)
				}

				p.mu.Lock()
				if len(p.queue) == 0 && p.inFlight == 0 {
					p.closed = true
					p.cond.Broadcast()
				}
				p.mu.Unlock()
			}
		}()
	}

	// Handle empty seed edge case.
	p.mu.Lock()
	if len(p.queue) == 0 && p.inFlight == 0 {
		p.closed = true
		p.cond.Broadcast()
	}
	p.mu.Unlock()

	wg.Wait()
}

func (p *Pool) pop(ctx context.Context) (domain.Task, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for len(p.queue) == 0 {
		if p.aborted || p.closed || ctx.Err() != nil {
			return domain.Task{}, false
		}
		if p.inFlight == 0 {
			p.closed = true
			p.cond.Broadcast()
			return domain.Task{}, false
		}
		p.cond.Wait()
	}

	if p.aborted || ctx.Err() != nil {
		return domain.Task{}, false
	}

	task := p.queue[0]
	p.queue = p.queue[1:]
	p.inFlight++
	return task, true
}
