// No test reaches the network. A request that leaves the test process goes to an
// address nothing listens on (the test window's own origin, http://localhost:3000):
// it is refused, its error is printed after the test has passed, and the test proves
// nothing about the answer it never got. Every request a component sends in a test is
// answered by a mock; one that is not fails the test that sent it, naming the request.
//
// The test window (happy-dom) sends XMLHttpRequest and fetch through Node's http and
// https modules, so refusing those catches axios, fetch and source-map loads alike.
// The refusal alone is not enough: the code under test catches it like any network
// failure and shows its "could not reach" state, so the test would still pass. Each
// request is therefore recorded, and the test fails once it has finished.
import http from 'node:http'
import https from 'node:https'
import { afterEach, expect } from 'vitest'

const sent: string[] = []

function refuse(module: string) {
  return (...request: unknown[]): never => {
    const target = request[0]
    const address =
      typeof target === 'string' || target instanceof URL
        ? String(target)
        : JSON.stringify(target, ['protocol', 'hostname', 'host', 'port', 'path', 'method'])
    sent.push(`${module} ${address}`)
    throw new Error(`A test sent a real ${module} request (${address}); it is refused, see src/testing/noNetwork.ts`)
  }
}

for (const [name, module] of [['http', http], ['https', https]] as const) {
  Object.assign(module, { request: refuse(name), get: refuse(name) })
}

afterEach(() => {
  const requests = sent.splice(0)
  expect(
    requests,
    'this test sent a real network request. Answer it with a mock: ' +
      "vi.mock('axios', ...) for the page's own calls, or the dependency the code takes as a parameter",
  ).toEqual([])
})
