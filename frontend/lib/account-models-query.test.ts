import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { AccountModelsQuery } from "./account-models-query.ts"

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason: unknown) => void
  const promise = new Promise<T>((resolvePromise, rejectPromise) => {
    resolve = resolvePromise
    reject = rejectPromise
  })
  return { promise, resolve, reject }
}

const flush = () => new Promise<void>((resolve) => setImmediate(resolve))

test("concurrent requests for one station/account share a single active fetch", async () => {
  const query = new AccountModelsQuery()
  const response = deferred<string[]>()
  let calls = 0
  const fetchModels = async (stationID: number, accountID: number) => {
    calls++
    assert.equal(stationID, 1)
    assert.equal(accountID, 10)
    return response.promise
  }

  const first = query.load(1, 10, fetchModels)
  const second = query.load(1, 10, fetchModels)
  await flush()
  assert.equal(calls, 1)
  response.resolve(["gpt-test"])
  assert.deepEqual(await Promise.all([first, second]), [["gpt-test"], ["gpt-test"]])
  await flush()
  assert.equal(query.inFlightCount, 0)
})

test("station and account identities never share requests", async () => {
  const query = new AccountModelsQuery()
  const first = deferred<string[]>()
  const second = deferred<string[]>()
  const third = deferred<string[]>()
  const calls: string[] = []
  const fetchModels = (name: string, result: Promise<string[]>) => async (stationID: number, accountID: number) => {
    calls.push(`${name}:${stationID}:${accountID}`)
    return result
  }

  const one = query.load(1, 10, fetchModels("one", first.promise))
  const otherStation = query.load(2, 10, fetchModels("station", second.promise))
  const otherAccount = query.load(1, 11, fetchModels("account", third.promise))
  await flush()
  assert.deepEqual(calls.sort(), ["account:1:11", "one:1:10", "station:2:10"])
  first.resolve(["one"])
  second.resolve(["station"])
  third.resolve(["account"])
  assert.deepEqual(await Promise.all([one, otherStation, otherAccount]), [["one"], ["station"], ["account"]])
})

test("aborting one caller only cancels its wait, not the shared fetch or other caller", async () => {
  const query = new AccountModelsQuery()
  const response = deferred<string[]>()
  const firstAbort = new AbortController()
  let calls = 0
  const fetchModels = async () => {
    calls++
    return response.promise
  }
  const first = query.load(1, 10, fetchModels, firstAbort.signal)
  const second = query.load(1, 10, fetchModels)
  await flush()
  firstAbort.abort()
  await assert.rejects(first, { name: "AbortError" })
  assert.equal(calls, 1)
  assert.equal(query.inFlightCount, 1)

  response.resolve(["gpt-test"])
  assert.deepEqual(await second, ["gpt-test"])
  await flush()
  assert.equal(query.inFlightCount, 0)
})

test("failures are not cached; brief successes dedupe StrictMode, expire and explicit retry bypasses", async () => {
  let now = 0
  const query = new AccountModelsQuery(128, 800, () => now)
  let calls = 0
  const fetchModels = async () => {
    calls++
    if (calls === 1) throw new Error("HTTP 429")
    return ["gpt-recovered"]
  }

  const first = query.load(1, 10, fetchModels)
  const joined = query.load(1, 10, fetchModels)
  await assert.rejects(first, /HTTP 429/)
  await assert.rejects(joined, /HTTP 429/)
  assert.deepEqual(await query.load(1, 10, fetchModels), ["gpt-recovered"])
  assert.deepEqual(await query.load(1, 10, fetchModels), ["gpt-recovered"])
  assert.equal(calls, 2)
  assert.deepEqual(await query.load(1, 10, fetchModels, undefined, true), ["gpt-recovered"])
  assert.equal(calls, 3)
  now = 801
  assert.deepEqual(await query.load(1, 10, fetchModels), ["gpt-recovered"])
  assert.equal(calls, 4)
  assert.equal(query.inFlightCount, 0)
})

test("in-flight entries have a hard capacity bound", async () => {
  const query = new AccountModelsQuery(1)
  const first = deferred<string[]>()
  let calls = 0
  const one = query.load(1, 10, async () => { calls++; return first.promise })
  await flush()

  await assert.rejects(query.load(1, 11, async () => { calls++; return ["unexpected"] }), /请求过多/)
  assert.equal(calls, 1)
  assert.equal(query.inFlightCount, 1)
  first.resolve(["first"])
  await one
  assert.equal(query.inFlightCount, 0)
})

test("an already-aborted caller does not start a request", async () => {
  const query = new AccountModelsQuery()
  const controller = new AbortController()
  controller.abort()
  let calls = 0

  await assert.rejects(query.load(1, 10, async () => { calls++; return ["never"] }, controller.signal), { name: "AbortError" })
  assert.equal(calls, 0)
  assert.equal(query.inFlightCount, 0)
})
