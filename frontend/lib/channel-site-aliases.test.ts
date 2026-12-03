import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { MAX_CHANNEL_SITE_ALIASES, normalizeChannelSiteAlias, parseChannelSiteAliasList } from "./channel-site-aliases.ts"

test("normalizes host casing, schemes, and trailing dots consistently", () => {
  assert.equal(normalizeChannelSiteAlias("  API.Example.COM.  "), "api.example.com")
  assert.equal(normalizeChannelSiteAlias("HTTPS://API.Example.COM./"), "api.example.com")
  assert.equal(normalizeChannelSiteAlias("http://Api.Example.Com"), "api.example.com")
  const normalized = normalizeChannelSiteAlias("api.example.com")
  assert.equal(normalizeChannelSiteAlias(normalized), normalized, "canonical hosts are idempotent")
})

test("preserves explicit non-default ports for URL and bare-host inputs", () => {
  assert.equal(normalizeChannelSiteAlias("https://API.example.com:8443/"), "api.example.com:8443")
  assert.equal(normalizeChannelSiteAlias("api.example.com:8443"), "api.example.com:8443")
  assert.equal(normalizeChannelSiteAlias("http://api.example.com:8080/"), "api.example.com:8080")
})

test("parses line and comma lists, canonicalizes, and deduplicates without reordering", () => {
  const parsed = parseChannelSiteAliasList("API.Example.COM\nhttps://api.example.com/, shop.example.com,\nSHOP.example.com")
  assert.deepEqual(parsed, ["api.example.com", "shop.example.com"])
  assert.deepEqual(parseChannelSiteAliasList(parsed.join("\n")), parsed, "normalization and dedupe are idempotent")
  assert.equal(MAX_CHANNEL_SITE_ALIASES, 32)
})

test("rejects wildcard, path, query, fragment, and non-HTTP aliases", () => {
  for (const invalid of ["*.example.com", "api.example.com/path", "api.example.com?x=1", "api.example.com#fragment", "ftp://api.example.com"]) {
    assert.throws(() => normalizeChannelSiteAlias(invalid), Error, `reject ${invalid}`)
  }
})

test("enforces the configured alias-count limit", () => {
  assert.equal(parseChannelSiteAliasList(Array.from({ length: MAX_CHANNEL_SITE_ALIASES }, (_, i) => `a${i}.example.com`).join("\n")).length, MAX_CHANNEL_SITE_ALIASES)
  assert.throws(() => parseChannelSiteAliasList(Array.from({ length: MAX_CHANNEL_SITE_ALIASES + 1 }, (_, i) => `a${i}.example.com`).join(",")), /最多填写 32 个/)
})
