declare module 'node:test' {
  type HookFn = () => void | Promise<void>
  type TestFn = () => void | Promise<void>

  export function describe(name: string, fn: TestFn): Promise<void>
  export function it(name: string, fn: TestFn): Promise<void>
  export function test(name: string, fn: TestFn): Promise<void>
  export function before(fn: HookFn): void
  export function after(fn: HookFn): void
  export function beforeEach(fn: HookFn): void
  export function afterEach(fn: HookFn): void

  export default test
}

declare module 'node:assert/strict' {
  type ErrorMatcher =
    | RegExp
    | (new (...args: never[]) => Error)
    | ((error: unknown) => boolean)
    | Record<string, unknown>

  const assert: {
    ok(value: unknown, message?: string): asserts value
    equal<T>(actual: unknown, expected: T, message?: string): asserts actual is T
    notEqual(actual: unknown, expected: unknown, message?: string): void
    deepEqual<T>(actual: unknown, expected: T, message?: string): asserts actual is T
    match(value: string, regExp: RegExp, message?: string): void
    throws(block: () => unknown, error?: ErrorMatcher, message?: string): void
    rejects(block: (() => Promise<unknown>) | Promise<unknown>, error?: ErrorMatcher, message?: string): Promise<void>
  }

  export default assert
}
