import { WorkerError } from './worker-policy.ts'

export function deadlineError(retryAfterMs: number | null = null): WorkerError {
  return new WorkerError('CRAWL_DEADLINE_EXCEEDED', 'The total accepted crawl deadline was exceeded', 504, retryAfterMs)
}

/** Bounded wait; the owner must also pass the signal into and clean up the underlying operation. */
export async function abortable<T>(operation: Promise<T>, signal: AbortSignal): Promise<T> {
  let cancel: () => void = () => {}
  try {
    // Even an already-cancelled waiter must observe the promise it was given.
    return await Promise.race([
      new Promise<never>((_resolve, reject) => {
        cancel = () => reject(signal.reason as unknown)
        signal.addEventListener('abort', cancel, { once: true })
        if (signal.aborted) cancel()
      }),
      operation,
    ])
  } finally {
    signal.removeEventListener('abort', cancel)
  }
}
