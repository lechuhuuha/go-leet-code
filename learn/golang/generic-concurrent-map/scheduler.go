package main

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const maxRetries = 3

type Job struct {
	RequestID  string
	CustomerID string
	OrderID    int
}

type Scheduler struct {
	mu                  sync.Mutex
	pending             map[string][]Job // CustomerID -> Job wait before move to ready
	ready               ReadySlice       // Customer ready for worker to process
	processing          map[int]Job      // OrderID -> worker claimed job
	processingCustomers map[string]bool  // CustomerID -> is processing
	retryWaiting        map[string]bool  // CustomerID -> is wait to retry
	notify              chan struct{}
	retryCounts         map[int]int                // OrderID -> retry count
	failed              map[int]Job                // OrderID -> permanently failed job
	runningCancels      map[int]context.CancelFunc // OrderID -> cancel func
}

type ReadySlice []string

func (s *ReadySlice) Pop() string {
	if len(*s) == 0 {
		return ""
	}
	customerID := (*s)[0]
	(*s)[0] = ""

	*s = (*s)[1:]
	return customerID
}

func (s *ReadySlice) Push(customerID string) {
	*s = append(*s, customerID)
}

func (s *ReadySlice) Unshift(customerID string) {
	*s = append(*s, "")
	copy((*s)[1:], *s)
	(*s)[0] = customerID
}

func (s *ReadySlice) Len() int {
	return len(*s)
}

func NewScheduler() *Scheduler {
	return &Scheduler{
		pending:             make(map[string][]Job),
		ready:               ReadySlice{},
		mu:                  sync.Mutex{},
		notify:              make(chan struct{}),
		processing:          make(map[int]Job),
		processingCustomers: map[string]bool{},
		retryWaiting:        make(map[string]bool),
		retryCounts:         make(map[int]int),
		failed:              make(map[int]Job),
		runningCancels:      make(map[int]context.CancelFunc),
	}
}

func (s *Scheduler) Submit(job Job) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.submit(job)
}

func (s *Scheduler) submit(job Job) {
	// Add the job to the correct CustomerID queue.
	customerID := job.CustomerID
	wasEmpty := len(s.pending[customerID]) == 0

	// the purpose of this excersise it to maintain fairness for each customer and strict FIFO
	// meaning each customer should a chance to run request when their request come
	// and each of their order must be in strict FIFO
	s.pending[customerID] = append(s.pending[customerID], job)

	// meaning there is no worker process this customer
	if wasEmpty && !s.processingCustomers[customerID] && !slices.Contains(s.ready, customerID) {
		// then we allow this customer to process
		s.ready.Push(customerID)
		s.notifyLocked()
	}
}

func (s *Scheduler) notifyLocked() {
	// Wake waiting workers, then create a new notification channel.
	close(s.notify)
	// each go routine close different chan, avoid panic: close of closed channel
	// Creating a new channel allows future workers to wait for the next notification.
	s.notify = make(chan struct{})
}

func (s *Scheduler) Next() (Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.Pop()
}

func (s *Scheduler) WaitNext(ctx context.Context) (Job, bool) {
	for {
		s.mu.Lock()
		// ctx is return and we can check for the err on why
		if ctx.Err() != nil {
			s.mu.Unlock()
			return Job{}, false
		}
		// if the queue is ready to pop
		if s.ready.Len() > 0 {
			job, ok := s.Pop()
			s.mu.Unlock()
			return job, ok
		}
		// acquire the notify chan
		notify := s.notify
		// so the main reason its because we wake go routine by use close chan
		// so if the worker listen on the new chan
		// they never knew about the close one
		// which lead to them miss the notify
		// and all go worker might miss which make the notification lost
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return Job{}, false
		case <-notify:
		}
	}
}

func (s *Scheduler) WaitReady(ctx context.Context) bool {
	for {
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return false
		}
		// if the queue is ready to pop
		if s.ready.Len() > 0 {
			s.mu.Unlock()
			return true
		}
		notify := s.notify
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return false
		case <-notify:
		}
	}
}

func (s *Scheduler) RetryReady(customerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.retryWaiting[customerID] {
		return false
	}

	if len(s.pending[customerID]) == 0 || slices.Contains(s.ready, customerID) {
		return false
	}

	delete(s.retryWaiting, customerID)
	delete(s.processingCustomers, customerID)

	s.ready.Push(customerID)

	s.notifyLocked()

	return true
}

// Make the retry item ready for worker to pickup
func (s *Scheduler) RetryReadyItem(item RetryItem) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	customerID := item.CustomerID

	if !s.retryWaiting[customerID] {
		return false
	}

	// strict FIFO, only retry first order and each customer only retry one order at a time
	if len(s.pending[customerID]) == 0 || s.pending[customerID][0].OrderID != item.OrderID {
		return false
	}

	// maximum attempt reached
	if item.Attempt != s.retryCounts[item.OrderID] {
		return false
	}

	// if this customer not in the ready state
	if slices.Contains(s.ready, customerID) {
		return false
	}

	// reset the state of this customer
	delete(s.retryWaiting, customerID)
	delete(s.processingCustomers, customerID)

	// requeue this customer and notify worker to pick it up
	s.ready.Push(customerID)
	s.notifyLocked()

	return true
}

func (s *Scheduler) Pop() (Job, bool) {
	// Select the next job using round-robin.
	// Return false if no jobs are pending.
	if s.ready.Len() == 0 {
		return Job{}, false
	}
	// pop the customerID
	customerID := s.ready.Pop()
	// get the first request of the current customer ready
	jobs := s.pending[customerID]
	job := jobs[0]
	jobs[0] = Job{}
	if len(jobs) == 1 {
		// No more pending jobs for this customer.
		delete(s.pending, customerID)
	} else {
		s.pending[customerID] = jobs[1:]
	}
	s.processingCustomers[customerID] = true
	s.processing[job.OrderID] = job

	return job, true
}

// ACK marks a claimed job as successfully processed.
func (s *Scheduler) Ack(job Job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	orderID := job.OrderID
	claimedJob, ok := s.processing[job.OrderID]
	if !ok {
		return false
	}
	customerID := claimedJob.CustomerID

	delete(s.processing, orderID)
	delete(s.processingCustomers, customerID)
	delete(s.retryCounts, orderID)
	if len(s.pending[customerID]) > 0 {
		// if this customer A finished process order A
		// and there is still order from this customer, we add it into the ready slice
		s.ready.Push(customerID)

		s.notifyLocked()
	}
	return true
}

// NACK requeues a claimed job for another attempt.
func (s *Scheduler) Nack(job Job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	orderID := job.OrderID
	claimedJob, ok := s.processing[job.OrderID]
	if !ok {
		return false
	}
	customerID := claimedJob.CustomerID

	delete(s.processing, orderID)

	s.retryCounts[orderID]++
	// Requeue at the front to preserve strict FIFO.
	// make sure that orders of the customer will be process FIFO
	s.pending[customerID] = append(
		[]Job{claimedJob},
		s.pending[customerID]...,
	)

	s.retryWaiting[customerID] = true
	return true
}

func (s *Scheduler) Fail(job Job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	claimedJob, ok := s.processing[job.OrderID]
	if !ok {
		return false
	}
	customerID := claimedJob.CustomerID
	orderID := claimedJob.OrderID
	delete(s.processing, orderID)
	delete(s.retryWaiting, customerID)

	s.failed[orderID] = claimedJob

	return true
}

func (s *Scheduler) RetryCount(orderID int) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.retryCounts[orderID]
}

func (s *Scheduler) CancelWaitingRetry(customerID string, orderID int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.retryWaiting[customerID] {
		return false
	}

	// strict FIFO, only retry first order and each customer only retry one order at a time
	if len(s.pending[customerID]) == 0 || s.pending[customerID][0].OrderID != orderID {
		return false
	}

	jobs := s.pending[customerID]
	jobs[0] = Job{}
	s.pending[customerID] = jobs[1:]

	delete(s.retryCounts, orderID)
	delete(s.retryWaiting, customerID)
	delete(s.processingCustomers, customerID)

	if len(s.pending[customerID]) > 0 {
		// requeue this customer and notify worker to pick it up
		fmt.Println(s.pending[customerID])
		s.ready.Push(customerID)
		s.notifyLocked()
	}
	return true
}

func (s *Scheduler) RegisterRunningCancel(
	orderID int,
	cancel context.CancelFunc,
) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.processing[orderID]; !ok {
		return false
	}

	s.runningCancels[orderID] = cancel

	return true
}

func (s *Scheduler) CancelRunningJob(orderID int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Println(s.processing)
	if _, ok := s.processing[orderID]; !ok {
		return false
	}

	cancel, ok := s.runningCancels[orderID]

	if !ok {
		return false
	}

	cancel()
	return true
}

func (s *Scheduler) UnregisterRunningCancel(orderID int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.runningCancels, orderID)
}

func RunScheduler(
	ctx context.Context,
	scheduler *Scheduler,
	sem *unboundedSemaphore,
	workers int,
	incoming chan<- RetryItem,
	fn func(context.Context, Job) error,
) {
	wg := sync.WaitGroup{}

	if workers <= 0 {
		workers = 1
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()

			for {
				select {
				case <-ctx.Done():
					return
				default:
					isReady := scheduler.WaitReady(ctx)
					if !isReady {
						fmt.Println("ctx finished")
						return
					}

					if err := sem.Acquire(ctx); err != nil {
						fmt.Println("err sem.Acquire", err)
						return
					}

					if err := ctx.Err(); err != nil {
						fmt.Println("err ctx.Err()", err)
						sem.Release()
						return
					}

					// so we make sure that order A1 of customer A will be process until failure
					// A2 will have to wait and will not be in ready slice so the next func will not call that customer
					// it will call other customer to process
					job, ok := scheduler.Next()
					if !ok {
						fmt.Println("no ready job, continue")
						sem.Release()
						continue
					}
					jobCtx, cancel := context.WithCancel(ctx)
					defer cancel()

					// This ensures sem.Release() executes whenever fn returns, including during panic unwinding.
					// An unrecovered panic would still terminate the program.
					func(ctx context.Context) {
						if ok := scheduler.RegisterRunningCancel(job.OrderID, cancel); !ok {
							// Handle the unexpected registration failure.
							// The claimed job must not be left in processing.
							cancel()
							sem.Release()

							if !scheduler.Fail(job) {
								fmt.Printf("Cannot finalize order %d\n", job.OrderID)
							}

							return

						}

						defer func() {
							scheduler.UnregisterRunningCancel(job.OrderID)
							cancel()
						}()

						err := func() error {
							defer sem.Release()
							return fn(ctx, job)
						}()
						if ctx.Err() != nil {
							scheduler.Fail(job)
							return
						}
						if err != nil {

							fmt.Printf("Order %d failed: %v\n", job.OrderID, err)
							if scheduler.RetryCount(job.OrderID) >= maxRetries {
								if !scheduler.Fail(job) {
									fmt.Printf("Failed to mark order %d as FAILED\n", job.OrderID)
								}
								return
							}

							if !scheduler.Nack(job) {
								return
							}

							retryItem := RetryItem{
								CustomerID: job.CustomerID,
								OrderID:    job.OrderID,
								Attempt:    scheduler.RetryCount(job.OrderID),
								RetryAt:    time.Now().Add(retryDelayWithJitter(scheduler.RetryCount(job.OrderID))),
							}
							// need to release semaphore before send retry item to avoid block the release
							select {
							case <-ctx.Done():
								return
							case incoming <- retryItem:
							}
							return
						}
						scheduler.Ack(job)
					}(jobCtx)
				}
			}
		}(i)

	}
	wg.Wait()
}

func RunRetryScheduler(
	ctx context.Context,
	incoming <-chan RetryItem,
	scheduler *Scheduler,
) {
	retryQueue := NewRetryQueue([]RetryItem{})
	heap.Init(retryQueue)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()

	var timerCh <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case item, ok := <-incoming:
			if !ok {
				return
			}
			heap.Push(retryQueue, item)

			timerCh = resetRetryTimer(timer, retryQueue)

		case <-timerCh:
			now := time.Now()

			for retryQueue.Len() > 0 && !retryQueue.items[0].RetryAt.After(now) {
				if ctx.Err() != nil {
					return
				}

				item := heap.Pop(retryQueue).(RetryItem)
				scheduler.RetryReadyItem(item)
			}

			timerCh = resetRetryTimer(timer, retryQueue)
		}
	}
}

func resetRetryTimer(timer *time.Timer, retryQueue *RetryQueue) <-chan time.Time {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}

	if retryQueue.Len() == 0 {
		return nil
	}

	duration := max(time.Until(retryQueue.items[0].RetryAt), 0)

	timer.Reset(duration)
	return timer.C
}

func UseScheduler() {
	scheduler := NewScheduler()
	jobs := []Job{
		{
			RequestID:  "1",
			CustomerID: "1",
			OrderID:    1,
		},
		{
			RequestID:  "2",
			CustomerID: "1",
			OrderID:    2,
		},
		{
			RequestID:  "3",
			CustomerID: "2",
			OrderID:    3,
		},
		{
			RequestID:  "4",
			CustomerID: "2",
			OrderID:    4,
		},
		{
			RequestID:  "5",
			CustomerID: "3",
			OrderID:    5,
		},
	}

	for _, job := range jobs {
		scheduler.Submit(job)
	}

	for i := 0; i < len(jobs); i++ {
		fmt.Println(scheduler.Next())
	}
}

func UseAnotherScheduler(ctx context.Context) {
	scheduler := NewScheduler()

	scheduler.Submit(Job{RequestID: "1", CustomerID: "A", OrderID: 1})
	scheduler.Submit(Job{RequestID: "2", CustomerID: "A", OrderID: 2})
	scheduler.Submit(Job{RequestID: "3", CustomerID: "B", OrderID: 3})
	scheduler.Submit(Job{RequestID: "4", CustomerID: "B", OrderID: 4})

	// A gets the first turn.
	job, _ := scheduler.Next()
	fmt.Println("Next:", job.OrderID)

	// A new customer arrives while scheduling is in progress.
	scheduler.Submit(Job{RequestID: "5", CustomerID: "C", OrderID: 5})

	for {
		job, ok := scheduler.Next()
		if !ok {
			break
		}

		fmt.Println("Next:", job.OrderID)
	}
}

func useWaitNext(ctx context.Context) {
	scheduler := NewScheduler()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var wg sync.WaitGroup

	for i := 1; i <= 3; i++ {
		wg.Add(1)

		go func(workerID int) {
			defer wg.Done()

			fmt.Printf("Worker %d waiting...\n", workerID)

			job, ok := scheduler.WaitNext(ctx)
			if !ok {
				fmt.Printf("Worker %d stopped waiting\n", workerID)
				return
			}

			fmt.Printf("Worker %d received order %d\n", workerID, job.OrderID)
		}(i)
	}

	time.Sleep(200 * time.Millisecond)

	scheduler.Submit(Job{
		RequestID:  "R1",
		CustomerID: "A",
		OrderID:    1,
	})

	wg.Wait()
}

func useConcurrentScheduler(ctx context.Context) {
	scheduler := NewScheduler()

	var wg sync.WaitGroup

	for i := 1; i <= 100; i++ {
		wg.Add(1)

		go func(orderID int) {
			defer wg.Done()

			scheduler.Submit(Job{
				RequestID:  fmt.Sprintf("R%d", orderID),
				CustomerID: fmt.Sprintf("C%d", orderID%5),
				OrderID:    orderID,
			})
		}(i)
	}

	wg.Wait()

	count := 0
	for count < 100 {
		job, ok := scheduler.WaitNext(ctx)
		if !ok {
			break
		}
		scheduler.Ack(job)

		count++
	}

	fmt.Printf("Processed %d/100 jobs\n", count)
}

func useRunScheduler(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	scheduler := NewScheduler()
	sem := NewUnboundedSemaphore(3)

	jobs := []Job{
		{CustomerID: "A", OrderID: 1},
		{CustomerID: "A", OrderID: 2},
		{CustomerID: "A", OrderID: 3},
		{CustomerID: "A", OrderID: 4},
		{CustomerID: "A", OrderID: 5},
		{CustomerID: "B", OrderID: 101},
		{CustomerID: "B", OrderID: 102},
		{CustomerID: "C", OrderID: 201},
	}

	for _, job := range jobs {
		scheduler.Submit(job)
	}

	var completed atomic.Int32
	var active atomic.Int32
	var maxObserved atomic.Int32
	incoming := make(chan RetryItem, 10)

	RunScheduler(ctx, scheduler, sem, 5, incoming,
		func(ctx context.Context, job Job) error {
			current := active.Add(1)
			defer active.Add(-1)

			// Track maximum concurrency.
			for {
				old := maxObserved.Load()
				if current <= old ||
					maxObserved.CompareAndSwap(old, current) {
					break
				}
			}

			fmt.Printf(
				"START customer=%s order=%d active=%d\n",
				job.CustomerID,
				job.OrderID,
				current,
			)

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}

			fmt.Printf("DONE order=%d\n", job.OrderID)

			if completed.Add(1) == int32(len(jobs)) {
				cancel()
			}

			return nil
		},
	)

	fmt.Printf(
		"Completed: %d/%d\nMax concurrency: %d\n",
		completed.Load(),
		len(jobs),
		maxObserved.Load(),
	)
}

func useRunRetryScheduler(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)

	scheduler := NewScheduler()
	incoming := make(chan RetryItem, 4)

	var wg sync.WaitGroup
	wg.Add(1)

	go func() {
		defer wg.Done()
		RunRetryScheduler(ctx, incoming, scheduler)
	}()

	defer func() {
		cancel()
		wg.Wait()
	}()

	// Prepare three failed orders.
	jobs := []Job{
		{CustomerID: "A", OrderID: 1},
		{CustomerID: "C", OrderID: 201},
		{CustomerID: "B", OrderID: 101},
	}

	for _, job := range jobs {
		scheduler.Submit(job)
	}

	for range jobs {
		job, ok := scheduler.Next()
		if !ok || !scheduler.Nack(job) {
			fmt.Println("FAIL: Could not prepare failed orders")
			return
		}
	}

	// Submit retries in an order different from their deadlines.
	start := time.Now()

	incoming <- RetryItem{
		CustomerID: "A",
		OrderID:    1,
		Attempt:    1,
		RetryAt:    start.Add(300 * time.Millisecond),
	}

	incoming <- RetryItem{
		CustomerID: "C",
		OrderID:    201,
		Attempt:    1,
		RetryAt:    start.Add(200 * time.Millisecond),
	}

	incoming <- RetryItem{
		CustomerID: "B",
		OrderID:    101,
		Attempt:    1,
		RetryAt:    start.Add(100 * time.Millisecond),
	}

	// Expected deadline order: B -> C -> A.
	expected := []string{"B", "C", "A"}

	for _, customerID := range expected {
		job, ok := scheduler.WaitNext(ctx)
		if !ok {
			fmt.Printf("FAIL: Timeout waiting for %s\n", customerID)
			return
		}

		fmt.Printf(
			"Retry customer=%s order=%d elapsed=%v\n",
			job.CustomerID,
			job.OrderID,
			time.Since(start).Round(time.Millisecond),
		)

		if job.CustomerID != customerID {
			fmt.Printf(
				"FAIL: Expected %s, got %s\n",
				customerID,
				job.CustomerID,
			)
			return
		}

		if !scheduler.Ack(job) {
			fmt.Println("FAIL: ACK failed")
			return
		}
	}

	fmt.Println("PASS: All retries activated in deadline order")

	// Verify a new retry works after the queue becomes empty.
	scheduler.Submit(Job{
		CustomerID: "D",
		OrderID:    301,
	})

	job, ok := scheduler.Next()
	if !ok || !scheduler.Nack(job) {
		fmt.Println("FAIL: Could not prepare D retry")
		return
	}

	incoming <- RetryItem{
		CustomerID: "D",
		OrderID:    301,
		Attempt:    1,
		RetryAt:    time.Now().Add(150 * time.Millisecond),
	}

	job, ok = scheduler.WaitNext(ctx)
	if !ok || job.CustomerID != "D" {
		fmt.Println("FAIL: New retry did not activate")
		return
	}

	if !scheduler.Ack(job) {
		fmt.Println("FAIL: D acknowledgment failed")
		return
	}

	fmt.Println("PASS: New retry works after queue becomes empty")
}

func useRunSchedulerWithRetry(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	scheduler := NewScheduler()
	sem := NewUnboundedSemaphore(3)
	incoming := make(chan RetryItem, 10)

	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		RunRetryScheduler(ctx, incoming, scheduler)
	}()

	jobs := []Job{
		{CustomerID: "A", OrderID: 1},
		{CustomerID: "A", OrderID: 2},
		{CustomerID: "B", OrderID: 101},
	}

	for _, job := range jobs {
		scheduler.Submit(job)
	}

	var a1Attempts atomic.Int32
	var a1Completed atomic.Bool
	var completed atomic.Int32

	RunScheduler(
		ctx,
		scheduler,
		sem,
		3,
		incoming,
		func(ctx context.Context, job Job) error {
			fmt.Printf(
				"START customer=%s order=%d\n",
				job.CustomerID,
				job.OrderID,
			)

			if job.OrderID == 1 {
				attempt := a1Attempts.Add(1)

				if attempt == 1 {
					fmt.Println("A1 failed on first attempt")
					return errors.New("temporary database error")
				}

				a1Completed.Store(true)
			}

			// A2 must not execute before A1 succeeds.
			if job.OrderID == 2 && !a1Completed.Load() {
				return errors.New("FIFO violation: A2 before A1")
			}

			fmt.Printf("DONE order=%d\n", job.OrderID)

			if completed.Add(1) == int32(len(jobs)) {
				cancel()
			}

			return nil
		},
	)

	wg.Wait()

	fmt.Printf(
		"Completed: %d/%d\nA1 attempts: %d\n",
		completed.Load(),
		len(jobs),
		a1Attempts.Load(),
	)

	if completed.Load() == int32(len(jobs)) &&
		a1Attempts.Load() == 2 {
		fmt.Println("PASS: Automatic retry and FIFO")
	} else {
		fmt.Println("FAIL: Retry integration")
	}
}

func useRetryAttemptCount(ctx context.Context) {
	s := NewScheduler()

	s.Submit(Job{CustomerID: "A", OrderID: 1})
	s.Submit(Job{CustomerID: "A", OrderID: 2})

	// A1 fails three times.
	for attempt := 1; attempt <= 3; attempt++ {
		if ctx.Err() != nil {
			fmt.Println("FAIL: Context cancelled")
			return
		}

		job, ok := s.Next()
		if !ok || job.OrderID != 1 {
			fmt.Println("FAIL: Expected A1")
			return
		}

		if !s.Nack(job) {
			fmt.Println("FAIL: NACK failed")
			return
		}

		count := s.RetryCount(job.OrderID)

		fmt.Printf(
			"Order %d failed, retry count=%d\n",
			job.OrderID,
			count,
		)

		if count != attempt {
			fmt.Println("FAIL: Incorrect retry count")
			return
		}

		if !s.RetryReady("A") {
			fmt.Println("FAIL: RetryReady failed")
			return
		}
	}

	// Fourth execution succeeds.
	job, ok := s.Next()
	if !ok || job.OrderID != 1 {
		fmt.Println("FAIL: Expected A1 retry")
		return
	}

	if !s.Ack(job) {
		fmt.Println("FAIL: ACK failed")
		return
	}

	if s.RetryCount(1) != 0 {
		fmt.Println("FAIL: Retry count not cleared")
		return
	}

	// A2 should now be eligible, with its own count.
	job, ok = s.Next()
	if !ok || job.OrderID != 2 || s.RetryCount(2) != 0 {
		fmt.Println("FAIL: A2 inherited A1 retry count")
		return
	}

	s.Ack(job)

	fmt.Println("PASS: Retry counts are tracked per order")
}

func useFailAfterMaxRetries(ctx context.Context) {
	s := NewScheduler()

	s.Submit(Job{CustomerID: "A", OrderID: 1})
	s.Submit(Job{CustomerID: "A", OrderID: 2})

	for attempt := 1; attempt <= maxRetries+1; attempt++ {
		if ctx.Err() != nil {
			fmt.Println("FAIL: Context cancelled")
			return
		}

		job, ok := s.Next()
		if !ok || job.OrderID != 1 {
			fmt.Println("FAIL: Expected A1")
			return
		}

		if s.RetryCount(job.OrderID) >= maxRetries {
			if !s.Fail(job) {
				fmt.Println("FAIL: Fail() returned false")
				return
			}
			fmt.Println("A1 permanently failed")
			break
		}

		if !s.Nack(job) {
			fmt.Println("FAIL: Nack() returned false")
			return
		}

		fmt.Printf(
			"A1 retry count=%d\n",
			s.RetryCount(job.OrderID),
		)

		if !s.RetryReady("A") {
			fmt.Println("FAIL: RetryReady() returned false")
			return
		}
	}

	// Check terminal failure state.
	s.mu.Lock()
	failedJob, failed := s.failed[1]
	s.mu.Unlock()

	if !failed || failedJob.OrderID != 1 {
		fmt.Println("FAIL: A1 not marked failed")
		return
	}
	s.Submit(Job{CustomerID: "B", OrderID: 101})

	// Customer A should be blocked, but B can still run.
	job, ok := s.Next()
	if !ok || job.OrderID != 101 {
		fmt.Println("FAIL: Expected B1, A2 must remain blocked")
		return
	}

	if !s.Ack(job) {
		fmt.Println("FAIL: ACK B1")
		return
	}

	if _, ok := s.Next(); ok {
		fmt.Println("FAIL: A2 should remain blocked")
		return
	}

	if s.RetryReady("A") {
		fmt.Println("FAIL: Failed customer should not retry")
		return
	}

	fmt.Println("PASS: Terminal failure and strict FIFO")
}

func retryDelay(attempt int) time.Duration {
	if attempt >= 5 {
		return time.Second
	}

	return 100 * time.Millisecond << (attempt - 1)
}

func retryDelayWithJitter(attempt int) time.Duration {
	baseDelay := retryDelay(attempt)
	halfDelay := baseDelay / 2
	jitteredDelay := rand.Int63n(int64(halfDelay)+1) + int64(halfDelay)

	return time.Duration(jitteredDelay)
}

func useRetryBackoff(ctx context.Context) {
	tests := []struct {
		attempt  int
		expected time.Duration
	}{
		{1, 100 * time.Millisecond},
		{2, 200 * time.Millisecond},
		{3, 400 * time.Millisecond},
		{4, 800 * time.Millisecond},
		{5, time.Second},
		{6, time.Second},
		{10, time.Second},
		{20, time.Second},
		{30, time.Second},
		{40, time.Second},
		{60, time.Second},
		{100, time.Second},
		{1000, time.Second},
	}

	for _, tt := range tests {
		if ctx.Err() != nil {
			fmt.Println("FAIL: Context cancelled")
			return
		}

		actual := retryDelay(tt.attempt)

		fmt.Printf(
			"Attempt=%d Expected=%v Actual=%v\n",
			tt.attempt,
			tt.expected,
			actual,
		)

		if actual != tt.expected {
			fmt.Printf(
				"FAIL: Incorrect delay for attempt %d\n",
				tt.attempt,
			)
			return
		}
	}

	fmt.Println("PASS: Exponential backoff")
}

func useRetryBackoffIntegration(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	scheduler := NewScheduler()
	sem := NewUnboundedSemaphore(2)
	incoming := make(chan RetryItem, 10)

	scheduler.Submit(Job{CustomerID: "A", OrderID: 1})
	scheduler.Submit(Job{CustomerID: "A", OrderID: 2})
	scheduler.Submit(Job{CustomerID: "B", OrderID: 101})

	var mu sync.Mutex
	var attemptTimes []time.Time
	var a2Executed atomic.Bool
	var b1Completed atomic.Bool

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		RunRetryScheduler(ctx, incoming, scheduler)
	}()

	go func() {
		defer wg.Done()

		RunScheduler(
			ctx,
			scheduler,
			sem,
			3,
			incoming,
			func(ctx context.Context, job Job) error {
				switch job.OrderID {
				case 1:
					mu.Lock()
					attemptTimes = append(attemptTimes, time.Now())
					attempt := len(attemptTimes)
					mu.Unlock()

					fmt.Printf("A1 execution=%d\n", attempt)
					return errors.New("temporary database error")

				case 2:
					a2Executed.Store(true)
					return nil

				case 101:
					b1Completed.Store(true)
					fmt.Println("B1 succeeded")
					return nil
				}

				return nil
			},
		)
	}()

	// Wait until A1 reaches its terminal FAILED state.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	permanentlyFailed := false

waitLoop:
	for {
		select {
		case <-ctx.Done():
			break waitLoop

		case <-ticker.C:
			scheduler.mu.Lock()
			_, permanentlyFailed = scheduler.failed[1]
			scheduler.mu.Unlock()

			if permanentlyFailed {
				break waitLoop
			}
		}
	}

	cancel()
	wg.Wait()

	if !permanentlyFailed {
		fmt.Println("FAIL: A1 did not reach FAILED state")
		return
	}

	mu.Lock()
	times := append([]time.Time(nil), attemptTimes...)
	mu.Unlock()

	if len(times) != maxRetries+1 {
		fmt.Printf(
			"FAIL: Expected %d executions, got %d\n",
			maxRetries+1,
			len(times),
		)
		return
	}

	// Verify actual delays between executions.
	for i := 1; i < len(times); i++ {
		elapsed := times[i].Sub(times[i-1])
		expected := retryDelay(i)

		fmt.Printf(
			"Retry=%d Expected=%v Actual=%v\n",
			i,
			expected,
			elapsed.Round(time.Millisecond),
		)
		minDelay := expected / 2

		// Allow a small measurement tolerance.
		if elapsed < minDelay-10*time.Millisecond {
			fmt.Printf("FAIL: Retry %d happened too early\n", i)
			return
		}
	}

	if a2Executed.Load() {
		fmt.Println("FAIL: A2 ran before A1 was resolved")
		return
	}

	if !b1Completed.Load() {
		fmt.Println("FAIL: B1 did not complete")
		return
	}

	if scheduler.RetryCount(1) != maxRetries {
		fmt.Println("FAIL: Incorrect retry count")
		return
	}

	fmt.Println("PASS: Exponential backoff and max retries")
	fmt.Println("PASS: A2 remained blocked")
	fmt.Println("PASS: B1 completed independently")
}

func useRetryJitter(ctx context.Context) {
	attempts := []int{1, 2, 3, 4, 5, 10, 100}

	for _, attempt := range attempts {
		base := retryDelay(attempt)
		minDelay := base / 2

		observed := make(map[time.Duration]bool)

		for i := 0; i < 100; i++ {
			if ctx.Err() != nil {
				fmt.Println("FAIL: Context cancelled")
				return
			}

			actual := retryDelayWithJitter(attempt)

			if actual < minDelay || actual > base {
				fmt.Printf(
					"FAIL: Attempt=%d, delay=%v, expected range=[%v,%v]\n",
					attempt, actual, minDelay, base,
				)
				return
			}

			observed[actual] = true

			if i < 3 {
				fmt.Printf(
					"Attempt=%d Base=%v Jittered=%v\n",
					attempt, base, actual,
				)
			}
		}

		if len(observed) < 2 {
			fmt.Printf("FAIL: No variation for attempt %d\n", attempt)
			return
		}
	}

	fmt.Println("PASS: Jitter stays within limits and varies")
}

func useRetryChannelBackpressure(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	incoming := make(chan RetryItem, 1)

	// Fill the channel.
	incoming <- RetryItem{OrderID: 1}

	sent := make(chan bool, 1)

	go func() {
		select {
		case <-ctx.Done():
			sent <- false

		case incoming <- RetryItem{OrderID: 2}:
			sent <- true
		}
	}()

	// Check whether the second send is blocked.
	select {
	case <-sent:
		fmt.Println("FAIL: Second send should be blocked")
		return

	case <-time.After(50 * time.Millisecond):
		fmt.Println("PASS: Worker blocked because channel is full")
	}

	// Retry scheduler consumes an item.
	item := <-incoming
	fmt.Printf("Consumed OrderID=%d\n", item.OrderID)

	// The blocked sender should now proceed.
	select {
	case ok := <-sent:
		if !ok {
			fmt.Println("FAIL: Sender was cancelled")
			return
		}

	case <-ctx.Done():
		fmt.Println("FAIL: Sender did not resume")
		return
	}

	item = <-incoming
	if item.OrderID != 2 {
		fmt.Println("FAIL: Expected OrderID=2")
		return
	}

	fmt.Printf("Consumed OrderID=%d\n", item.OrderID)
	fmt.Println("PASS: Backpressure without losing retry items")
}

func useRetryReadyItemValidation(ctx context.Context) {
	s := NewScheduler()

	s.Submit(Job{CustomerID: "A", OrderID: 1})
	s.Submit(Job{CustomerID: "A", OrderID: 2})

	job, ok := s.Next()
	if !ok || !s.Nack(job) {
		fmt.Println("FAIL: Could not NACK A1")
		return
	}

	// Pending queue: [A1, A2]
	// A1 retry count: 1
	// A2 retry count: 0

	// Wrong order ID, even though attempt matches A2's count.
	wrongItem := RetryItem{
		CustomerID: "A",
		OrderID:    2,
		Attempt:    0,
	}

	if s.RetryReadyItem(wrongItem) {
		fmt.Println("FAIL: Wrong OrderID accepted")
		return
	}

	fmt.Println("PASS: Wrong OrderID rejected")

	// Correct retry item.
	correctItem := RetryItem{
		CustomerID: "A",
		OrderID:    1,
		Attempt:    1,
	}

	if !s.RetryReadyItem(correctItem) {
		fmt.Println("FAIL: Correct retry rejected")
		return
	}

	job, ok = s.Next()
	if !ok || job.OrderID != 1 {
		fmt.Println("FAIL: Expected A1")
		return
	}

	if !s.Ack(job) {
		fmt.Println("FAIL: ACK A1")
		return
	}

	job, ok = s.Next()
	if !ok || job.OrderID != 2 {
		fmt.Println("FAIL: Expected A2")
		return
	}

	if !s.Ack(job) {
		fmt.Println("FAIL: ACK A2")
		return
	}

	fmt.Println("PASS: Strict FIFO preserved")
}

func useRetryDeadlineEnforcement(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	scheduler := NewScheduler()
	incoming := make(chan RetryItem, 1)

	done := make(chan struct{})
	go func() {
		defer close(done)
		RunRetryScheduler(ctx, incoming, scheduler)
	}()

	defer func() {
		cancel()
		<-done
	}()

	scheduler.Submit(Job{CustomerID: "A", OrderID: 1})
	scheduler.Submit(Job{CustomerID: "A", OrderID: 2})

	job, ok := scheduler.Next()
	if !ok || !scheduler.Nack(job) {
		fmt.Println("FAIL: Could not prepare A1 retry")
		return
	}

	retryAt := time.Now().Add(250 * time.Millisecond)

	incoming <- RetryItem{
		CustomerID: "A",
		OrderID:    1,
		Attempt:    1,
		RetryAt:    retryAt,
	}

	// Check that the retry has not activated early.
	select {
	case <-time.After(50 * time.Millisecond):
	case <-ctx.Done():
		fmt.Println("FAIL: Context cancelled")
		return
	}

	if job, ok := scheduler.Next(); ok {
		fmt.Printf(
			"FAIL: Order %d activated before deadline\n",
			job.OrderID,
		)
		return
	}

	fmt.Println("PASS: Retry not activated early")

	// Wait until the retry becomes eligible.
	job, ok = scheduler.WaitNext(ctx)
	if !ok {
		fmt.Println("FAIL: Retry never activated")
		return
	}

	if job.OrderID != 1 || time.Now().Before(retryAt) {
		fmt.Println("FAIL: Incorrect retry activation")
		return
	}

	if !scheduler.Ack(job) {
		fmt.Println("FAIL: ACK A1")
		return
	}

	// A2 should become eligible after A1 succeeds.
	job, ok = scheduler.Next()
	if !ok || job.OrderID != 2 {
		fmt.Println("FAIL: Expected A2")
		return
	}

	scheduler.Ack(job)

	fmt.Println("PASS: Deadline respected and FIFO preserved")
}

func useCancelWaitingRetry(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	s := NewScheduler()
	incoming := make(chan RetryItem, 2)

	done := make(chan struct{})
	go func() {
		defer close(done)
		RunRetryScheduler(ctx, incoming, s)
	}()

	defer func() {
		cancel()
		<-done
	}()

	s.Submit(Job{CustomerID: "A", OrderID: 1})
	s.Submit(Job{CustomerID: "A", OrderID: 2})
	s.Submit(Job{CustomerID: "B", OrderID: 101})

	// A1 fails.
	job, ok := s.Next()
	if !ok || job.OrderID != 1 || !s.Nack(job) {
		fmt.Println("FAIL: NACK A1")
		return
	}

	// B1 also fails.
	job, ok = s.Next()
	if !ok || job.OrderID != 101 || !s.Nack(job) {
		fmt.Println("FAIL: NACK B1")
		return
	}

	retryA := RetryItem{
		CustomerID: "A",
		OrderID:    1,
		Attempt:    1,
		RetryAt:    time.Now().Add(150 * time.Millisecond),
	}

	retryB := RetryItem{
		CustomerID: "B",
		OrderID:    101,
		Attempt:    1,
		RetryAt:    time.Now().Add(250 * time.Millisecond),
	}

	incoming <- retryA
	incoming <- retryB

	// Cancel A1 while its retry event is still scheduled.
	if !s.CancelWaitingRetry("A", 1) {
		fmt.Println("FAIL: Could not cancel A1")
		return
	}

	fmt.Println("PASS: A1 cancelled")

	// A2 should become eligible immediately.
	job, ok = s.Next()
	if !ok || job.OrderID != 2 {
		fmt.Println("FAIL: A2 remained blocked")
		return
	}

	if !s.Ack(job) {
		fmt.Println("FAIL: ACK A2")
		return
	}

	fmt.Println("PASS: A2 executed after cancellation")

	// Old A1 retry must not reactivate Customer A.
	// B1 should still retry normally.
	job, ok = s.WaitNext(ctx)
	if !ok || job.OrderID != 101 {
		fmt.Println("FAIL: Expected B1 retry")
		return
	}

	if !s.Ack(job) {
		fmt.Println("FAIL: ACK B1")
		return
	}

	if s.RetryReadyItem(retryA) {
		fmt.Println("FAIL: Cancelled A1 reactivated")
		return
	}

	if _, ok := s.Next(); ok {
		fmt.Println("FAIL: Unexpected ready order")
		return
	}

	fmt.Println("PASS: Stale A1 retry rejected")
	fmt.Println("PASS: B1 retried independently")
}

func useCancelWaitingRetryNoPending(ctx context.Context) {
	s := NewScheduler()

	// A1 is the only job.
	s.Submit(Job{CustomerID: "A", OrderID: 1})

	job, ok := s.Next()
	if !ok || job.OrderID != 1 {
		fmt.Println("FAIL: Expected A1")
		return
	}

	if !s.Nack(job) {
		fmt.Println("FAIL: NACK A1")
		return
	}

	if !s.CancelWaitingRetry("A", 1) {
		fmt.Println("FAIL: Cancel A1")
		return
	}

	// Submit a new order after cancellation.
	s.Submit(Job{CustomerID: "A", OrderID: 2})

	job, ok = s.Next()
	if !ok {
		fmt.Println("FAIL: Customer A is still blocked")
		return
	}

	if job.OrderID != 2 {
		fmt.Printf("FAIL: Expected A2, got %d\n", job.OrderID)
		return
	}

	if !s.Ack(job) {
		fmt.Println("FAIL: ACK A2")
		return
	}

	if s.RetryCount(1) != 0 {
		fmt.Println("FAIL: Cancelled order retry count remains")
		return
	}

	fmt.Println("PASS: Customer unblocked after cancellation")
	fmt.Println("PASS: New order processed successfully")
}

func useCancelRunningJob(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)

	s := NewScheduler()
	sem := NewUnboundedSemaphore(2)
	incoming := make(chan RetryItem, 10)

	s.Submit(Job{CustomerID: "A", OrderID: 1})
	s.Submit(Job{CustomerID: "A", OrderID: 2})
	s.Submit(Job{CustomerID: "B", OrderID: 101})

	aStarted := make(chan struct{})
	bStarted := make(chan struct{})
	aCancelled := make(chan struct{})
	bFinish := make(chan struct{})
	bDone := make(chan struct{})

	var a2Executed atomic.Bool
	done := make(chan struct{})

	go func() {
		defer close(done)

		RunScheduler(ctx, s, sem, 2, incoming,
			func(jobCtx context.Context, job Job) error {
				switch job.OrderID {
				case 1:
					close(aStarted)
					<-jobCtx.Done()
					close(aCancelled)
					return jobCtx.Err()

				case 2:
					a2Executed.Store(true)
					return nil

				case 101:
					close(bStarted)

					select {
					case <-jobCtx.Done():
						return jobCtx.Err()
					case <-bFinish:
						close(bDone)
						return nil
					}
				}

				return nil
			},
		)
	}()

	defer func() {
		cancel()
		<-done
	}()

	wait := func(ch <-chan struct{}, name string) bool {
		select {
		case <-ch:
			return true
		case <-ctx.Done():
			fmt.Printf("FAIL: Timeout waiting for %s\n", name)
			return false
		}
	}

	if !wait(aStarted, "A1 start") ||
		!wait(bStarted, "B1 start") {
		return
	}

	if !s.CancelRunningJob(1) {
		fmt.Println("FAIL: CancelRunningJob(A1)")
		return
	}

	if !wait(aCancelled, "A1 cancellation") {
		return
	}

	fmt.Println("PASS: A1 received cancellation")

	// B1 must remain unaffected.
	close(bFinish)
	if !wait(bDone, "B1 completion") {
		return
	}

	// Wait for both workers to finalize their job states.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	for {
		s.mu.Lock()
		_, aFailed := s.failed[1]
		_, aProcessing := s.processing[1]
		_, bProcessing := s.processing[101]
		_, aRegistered := s.runningCancels[1]
		_, bRegistered := s.runningCancels[101]
		s.mu.Unlock()

		if aFailed &&
			!aProcessing &&
			!bProcessing &&
			!aRegistered &&
			!bRegistered {
			break
		}

		select {
		case <-ticker.C:
		case <-ctx.Done():
			fmt.Println("FAIL: Jobs were not finalized correctly")
			return
		}
	}

	// A1 must not be requeued for automatic retry.
	if s.RetryCount(1) != 0 || len(incoming) != 0 {
		fmt.Println("FAIL: Cancelled A1 was scheduled for retry")
		return
	}

	// A2 must remain blocked under our terminal failure policy.
	if a2Executed.Load() {
		fmt.Println("FAIL: A2 executed")
		return
	}

	if _, ok := s.Next(); ok {
		fmt.Println("FAIL: A2 should remain blocked")
		return
	}

	// Cancellation registrations must be cleaned up.
	if s.CancelRunningJob(1) || s.CancelRunningJob(101) {
		fmt.Println("FAIL: Stale cancellation registration")
		return
	}

	s.mu.Lock()
	_, bFailed := s.failed[101]
	bWaiting := s.retryWaiting["B"]
	bPending := len(s.pending["B"]) > 0
	s.mu.Unlock()

	if bFailed || bWaiting || bPending {
		fmt.Println("FAIL: B1 was not completed successfully")
		return
	}

	fmt.Println("PASS: A1 terminal, no automatic retry")
	fmt.Println("PASS: A2 remains blocked")
	fmt.Println("PASS: B1 completed independently")
	fmt.Println("PASS: Cancellation functions cleaned up")
}

func useRunningCancelCleanup(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	s := NewScheduler()
	sem := NewUnboundedSemaphore(1)
	incoming := make(chan RetryItem, 1)

	s.Submit(Job{CustomerID: "A", OrderID: 1})

	executed := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		RunScheduler(ctx, s, sem, 1, incoming,
			func(ctx context.Context, job Job) error {
				close(executed)
				return nil
			},
		)
	}()

	defer func() {
		cancel()
		<-done
	}()

	select {
	case <-executed:
	case <-ctx.Done():
		fmt.Println("FAIL: A1 did not execute")
		return
	}

	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	for {
		s.mu.Lock()
		_, processing := s.processing[1]
		_, registered := s.runningCancels[1]
		s.mu.Unlock()

		if !processing && !registered {
			break
		}

		select {
		case <-ticker.C:
		case <-ctx.Done():
			fmt.Println("FAIL: Cancellation registration not cleaned up")
			return
		}
	}

	if s.CancelRunningJob(1) {
		fmt.Println("FAIL: Completed job can still be cancelled")
		return
	}

	fmt.Println("PASS: Completed job unregistered")
	fmt.Println("PASS: Worker remains reusable")
}
