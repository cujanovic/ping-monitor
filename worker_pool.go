package main

import "log"

// NewWorkerPool creates a bounded queue shared by normal and rapid checks.
func NewWorkerPool(workers int) *WorkerPool {
	wp := &WorkerPool{taskChan: make(chan func(), workers*2)}
	for i := 0; i < workers; i++ {
		wp.wg.Add(1)
		go wp.worker()
	}
	return wp
}

func (wp *WorkerPool) worker() {
	defer wp.wg.Done()
	for task := range wp.taskChan {
		func() {
			defer wp.pending.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Printf("Recovered from panic in worker: %v", r)
				}
			}()
			task()
		}()
	}
}

// Submit queues a task without waiting for space.
func (wp *WorkerPool) Submit(task func()) bool {
	return wp.enqueue(task, false)
}

func (wp *WorkerPool) enqueue(task func(), wait bool) bool {
	wp.mu.RLock()
	defer wp.mu.RUnlock()
	if wp.stopped {
		return false
	}
	wp.pending.Add(1)
	if wait {
		wp.taskChan <- task
		return true
	}
	select {
	case wp.taskChan <- task:
		return true
	default:
		wp.pending.Done()
		return false
	}
}

// Run waits for capacity and completion. A full queue must never be reported
// as a failed ping.
func (wp *WorkerPool) Run(task func()) bool {
	done := make(chan struct{})
	if !wp.enqueue(func() {
		defer close(done)
		task()
	}, true) {
		return false
	}
	<-done
	return true
}

// Stop rejects new tasks and drains all previously accepted tasks.
func (wp *WorkerPool) Stop() {
	wp.mu.Lock()
	if !wp.stopped {
		wp.stopped = true
		close(wp.taskChan)
	}
	wp.mu.Unlock()
	wp.wg.Wait()
}

// WaitForCompletion waits for submitted tasks without replacing the worker queue.
func (wp *WorkerPool) WaitForCompletion() {
	wp.mu.Lock()
	defer wp.mu.Unlock()
	wp.pending.Wait()
}
