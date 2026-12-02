/**
 * A promise whose settlement is controlled from outside. The authentication gate in
 * `stores/auth.ts` is one of these: it resolves with the user once a session exists and
 * stays pending while the login page is shown.
 */
export interface Deferred<T> {
  readonly promise: Promise<T>
  readonly settled: boolean
  resolve(value: T): void
}

export function createDeferred<T>(): Deferred<T> {
  let resolvePromise!: (value: T) => void
  let settled = false
  const promise = new Promise<T>((resolve) => {
    resolvePromise = resolve
  })
  return {
    promise,
    get settled() {
      return settled
    },
    resolve(value: T) {
      if (settled) return
      settled = true
      resolvePromise(value)
    },
  }
}
