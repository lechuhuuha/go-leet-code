package main

import "context"

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// useMapErr(ctx, cancel)
	// useBatch(ctx)
	// useBatchWithInterval(ctx)
	// useSharedSemaphore(ctx)
	// UseScheduler()
	// // UseAnotherScheduler(ctx)
	// useWaitNext(ctx)
	// useConcurrentScheduler(ctx)
	// useRunScheduler(ctx)
	// useRunRetryScheduler(ctx)
	// useRunSchedulerWithRetry(ctx)
	// useRetryAttemptCount(ctx)
	// useFailAfterMaxRetries(ctx)
	// useRetryBackoff(ctx)
	// useRetryBackoffIntegration(ctx)
	// useRetryJitter(ctx)
	// useRetryChannelBackpressure(ctx)
	// useRetryReadyItemValidation(ctx)
	// useRetryDeadlineEnforcement(ctx)
	// useCancelWaitingRetry(ctx)
	// useCancelWaitingRetryNoPending(ctx)
	useCancelRunningJob(ctx)
	useRunningCancelCleanup(ctx)
}
