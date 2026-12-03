import assert from "node:assert/strict"
import { test } from "node:test"
import { PUBLIC_MONITOR_POLL_INTERVAL_MS, PublicMonitorPolling } from "../lib/public-monitor-polling.ts"

async function flush() {
  for (let i = 0; i < 12; i++) await Promise.resolve()
}

function environment(t) {
  const original = Object.getOwnPropertyDescriptor(globalThis, "document")
  const document = new EventTarget()
  let hidden = false
  Object.defineProperty(document, "hidden", { get: () => hidden })
  Object.defineProperty(globalThis, "document", { configurable: true, value: document })
  t.mock.timers.enable({ apis: ["setTimeout"] })
  const pollers = []
  t.after(() => {
    for (const poller of pollers) poller.stop()
    if (original) Object.defineProperty(globalThis, "document", original)
    else Reflect.deleteProperty(globalThis, "document")
  })
  return {
    start(read, scheduled) {
      const poller = new PublicMonitorPolling(read, scheduled)
      pollers.push(poller)
      poller.start()
      return poller
    },
    visibility(value) { hidden = value; document.dispatchEvent(new Event("visibilitychange")) },
    async advance(ms) { t.mock.timers.tick(ms); await flush() },
  }
}

test("completed, stale, collecting and failed reads all wait a full 30 seconds", async (t) => {
  const env = environment(t)
  assert.equal(PUBLIC_MONITOR_POLL_INTERVAL_MS, 30_000)
  let calls = 0
  const scheduled = []
  // Snapshot freshness is independent of the browser read rate.
  const poller = env.start(async () => {
    calls++
    if (calls === 4) throw new Error("MOCK-ONLY failed read")
  }, (seconds) => scheduled.push(seconds))
  await poller.refresh()
  for (let completed = 1; completed <= 5; completed++) {
    assert.equal(calls, completed)
    for (const ms of [2_000, 1_000, 7_000, 19_999]) await env.advance(ms)
    assert.equal(calls, completed, "2/3/10-second ticks and snapshot expiry do not cause an early read")
    await env.advance(1)
    assert.equal(calls, completed + 1)
  }
  assert.ok(scheduled.every((seconds) => seconds === 30))
})

test("slow reads, manual refresh and foreground checks share one request and restart after completion", async (t) => {
  const env = environment(t)
  let release
  const held = new Promise((resolve) => { release = resolve })
  let calls = 0
  let active = 0
  let maximum = 0
  const poller = env.start(async () => {
    calls++; active++; maximum = Math.max(maximum, active)
    try { if (calls === 1) await held } finally { active-- }
  })
  const request = poller.refresh()
  assert.equal(poller.refresh(true), request)
  await flush()
  env.visibility(true)
  await env.advance(90_000)
  env.visibility(false)
  assert.equal(poller.refresh(true), request)
  assert.equal(calls, 1)
  release()
  await request
  await env.advance(29_999)
  assert.equal(calls, 1)
  await env.advance(1)
  assert.equal(calls, 2)
  assert.equal(maximum, 1)
})

test("hidden tabs pause, including initially hidden pages; restoring foreground checks immediately", async (t) => {
  const env = environment(t)
  env.visibility(true)
  let calls = 0
  const manual = []
  const poller = env.start(async (value) => { calls++; manual.push(value) })
  await env.advance(90_000)
  assert.equal(calls, 0)
  env.visibility(false)
  await flush()
  assert.equal(calls, 1)
  await env.advance(1_000)
  env.visibility(true)
  await env.advance(90_000)
  assert.equal(calls, 1)
  env.visibility(false)
  await flush()
  assert.equal(calls, 2)
  await poller.refresh(true)
  assert.equal(calls, 3, "manual refresh bypasses the interval")
  assert.deepEqual(manual, [false, false, true])
})

test("stopping or StrictMode trial cleanup never leaves a timer or a queued read", async (t) => {
  const env = environment(t)
  let calls = 0
  const trial = env.start(async () => { calls++ })
  trial.stop()
  await flush()
  assert.equal(calls, 0)
  const poller = env.start(async () => { calls++ })
  await poller.refresh()
  assert.equal(calls, 1)
  poller.stop()
  await env.advance(90_000)
  env.visibility(true)
  env.visibility(false)
  await poller.refresh(true)
  assert.equal(calls, 1)
})
