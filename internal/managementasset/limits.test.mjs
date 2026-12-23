// Run with: node --test internal/managementasset/limits.test.mjs
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";

const read = (name) => readFileSync(new URL(name, import.meta.url), "utf8");
const usage = {};
vm.runInNewContext(read("usage.js"), { __cpaUsageHarness: usage, TextEncoder, TextDecoder, atob, URL });
const h = {};
const sandbox = { __cpaLimitsHarness: h, __cpaPageKit: usage };
vm.runInNewContext(read("limits.js"), sandbox);
// Values built inside the sandbox carry its prototypes; compare their JSON shape.
const plain = (value) => JSON.parse(JSON.stringify(value));

const HOUR = 3600, DAY = 24 * HOUR, WEEK = 7 * DAY, STEP = 900;
const T0 = Date.UTC(2026, 11, 14) / 1000; // A Monday, 00:00 UTC.
const sample = (at, used, reset = null) => ({ at, used, reset });
// Readings every quarter hour; used(i) gives the percentage of reading i.
const run = (from, count, used, reset) => Array.from({ length: count }, (_, i) => sample(from + i * STEP, used(i), reset));
const near = (got, want, digits = 6) => assert.equal(+got.toFixed(digits), +want.toFixed(digits));

test("the helper kit is taken once and removed from the page", () => {
  assert.equal("__cpaPageKit" in sandbox, false);
  // Without the usage script there is no page, and nothing throws.
  vm.runInNewContext(read("limits.js"), {});
});

test("the period comes from the kind or the label", () => {
  assert.equal(h.periodOf({ kind: "weekly", label: "Weekly (Fable)" }), WEEK);
  assert.equal(h.periodOf({ kind: "monthly" }), 30 * DAY);
  assert.equal(h.periodOf({ kind: "session", label: "5-hour" }), 5 * HOUR);
  assert.equal(h.periodOf({ kind: "session", label: "30-minute" }), 1800);
  assert.equal(h.periodOf({ kind: "other", label: "3-day" }), 3 * DAY);
  assert.equal(h.periodOf({ kind: "other", label: "Primary" }), null);
  assert.equal(h.periodOf({ kind: "session", label: "0-hour" }), null);
});

test("normalizes the response and survives missing or broken fields", () => {
  const got = h.normalize({
    interval_seconds: 900, step_seconds: 3600, first_sample_at: T0,
    accounts: [
      { id: "claude-1111", provider: "claude", label: "Claude Max", windows: [
        { id: "seven_day", kind: "weekly", label: "Weekly", latest: { at: T0 + 900, used_percent: 21, resets_at: null }, samples: [[T0 + 900, 21, null], [T0, 20, T0 + DAY], ["x", 1], null], cycles: [{ observed_from: T0, observed_to: T0 + 900, last_percent: 21 }, {}, null] },
        { id: "empty", kind: "session", label: "5-hour", latest: null, samples: null }] },
      { id: "claude-2222", provider: "claude", label: "Claude Max", windows: [{ id: "seven_day", label: "Weekly", samples: [[T0, 140, null]] }] },
      null],
  });
  assert.equal(got.step, 3600);
  assert.deepEqual(plain(got.items.map((item) => item.name)), ["Claude Max #1111 · Weekly", "Claude Max #1111 · 5-hour", "Claude Max #2222 · Weekly"]);
  assert.deepEqual(plain(got.items[0].samples), [sample(T0, 20, T0 + DAY), sample(T0 + 900, 21)]);
  assert.equal(got.items[0].cycles.length, 1);
  assert.equal(got.items[1].latest, null);
  // Without "latest" the newest sample stands in, and percentages stay in range.
  assert.deepEqual(plain(got.items[2].latest), sample(T0, 100));
  assert.deepEqual(plain(h.normalize(null)), { interval: 900, step: 900, first: null, items: [] });
  assert.equal(h.normalize({ accounts: [{ id: "a", label: "One", windows: [{ id: "w", label: "Weekly" }] }] }).items[0].name, "Weekly");
});

test("a later reset time starts a new cycle at the old reset time", () => {
  const reset = T0 + HOUR;
  const cycles = h.splitCycles([...run(T0, 4, (i) => 80 + i, reset), ...run(T0 + HOUR + 60, 3, (i) => i, reset + WEEK)]);
  assert.equal(cycles.length, 2);
  assert.deepEqual(plain([cycles[0].at, cycles[0].early]), [null, false]);
  assert.deepEqual(plain([cycles[1].at, cycles[1].early, cycles[1].before, cycles[1].reset]), [reset, false, 83, reset + WEEK]);
});

test("small moves of the reset time and small dips are not a new cycle", () => {
  const reset = T0 + DAY;
  const cycles = h.splitCycles([sample(T0, 40, reset), sample(T0 + 900, 41, reset + 600), sample(T0 + 1800, 37, reset - 30), sample(T0 + 2700, 38, null)]);
  assert.equal(cycles.length, 1);
  assert.equal(cycles[0].reset, reset - 30);
});

test("a drop before the reset time is an early reset", () => {
  const reset = T0 + 3 * DAY;
  const cycles = h.splitCycles([...run(T0, 3, () => 87, reset), ...run(T0 + 2700, 3, (i) => 2 + i, reset)]);
  assert.equal(cycles.length, 2);
  assert.deepEqual(plain([cycles[1].early, cycles[1].at, cycles[1].before]), [true, T0 + 2700, 87]);
  // Exactly five points count, four do not.
  assert.equal(h.splitCycles([sample(T0, 9, reset), sample(T0 + 900, 4, reset)]).length, 2);
  assert.equal(h.splitCycles([sample(T0, 8, reset), sample(T0 + 900, 4, reset)]).length, 1);
});

test("a window that loses its reset time after the reset did not reset early", () => {
  const reset = T0 + 1000;
  const cycles = h.splitCycles([sample(T0, 40, reset), sample(T0 + 900, 40, reset), sample(T0 + 1800, 0), sample(T0 + 2700, 0), sample(T0 + 3600, 3, T0 + 5 * HOUR)]);
  assert.equal(cycles.length, 2);
  assert.deepEqual(plain([cycles[1].early, cycles[1].at, cycles[1].reset]), [false, reset, T0 + 5 * HOUR]);
  assert.deepEqual(plain(h.splitCycles([])), []);
});

// The store's own cases, so that the marks in the graph and the listed cycles agree.
const fixture = JSON.parse(readFileSync(new URL("../usagestore/testdata/limit_cycles.json", import.meta.url), "utf8"));
const minutes = (value) => (value == null ? null : T0 + value * 60);
for (const { name, samples, cycles } of fixture.cases) {
  test(`cycles as the server splits them: ${name}`, () => {
    const readings = samples.map(([at, used, reset]) => sample(minutes(at), used, minutes(reset)));
    const want = cycles.map(([from, to, reset, , early, start, peak, last]) => ({ from: minutes(from), to: minutes(to), reset: minutes(reset), early, start, peak, last }));
    const shape = (list) => plain(list.map((part) => ({ from: part.samples[0].at, to: part.to, reset: part.reset, early: part.early, start: part.start, peak: part.peak, last: part.last })));
    const byRules = h.splitCycles(readings);
    assert.deepEqual(shape(byRules), want);
    // Listed cycles give the same result, whether the server lists all of them or only the newest.
    assert.deepEqual(plain(h.splitCycles(readings, [...want].reverse())), plain(byRules));
    assert.deepEqual(plain(h.splitCycles(readings, want.slice(-1))), plain(byRules));
  });
}

test("listed cycles win over what thinned readings show", () => {
  // The hourly readings miss that 60% fell to 40% and rose again within the hour.
  const reset = T0 + 5 * DAY, readings = [0, 1, 2, 3].map((i) => sample(T0 + i * HOUR, 57 + i, reset));
  const known = [
    { from: T0 + HOUR + 1800, to: T0 + 3 * HOUR, reset, early: true, start: 40, peak: 60, last: 60 },
    { from: T0, to: T0 + HOUR + 900, reset, early: false, start: 57, peak: 60, last: 60 },
  ];
  assert.equal(h.splitCycles(readings).length, 1);
  const cycles = h.splitCycles(readings, known);
  assert.deepEqual(plain(cycles.map((part) => [part.at, part.early, part.before, part.start, part.samples.length])), [[null, false, null, 57, 2], [T0 + HOUR + 1800, true, 60, 40, 2]]);
  // A cycle too short for any hourly reading still has its mark.
  const brief = [{ ...known[0], from: T0 + 2 * HOUR }, { ...known[0], from: T0 + HOUR + 1800, to: T0 + HOUR + 2700 }, known[1]];
  assert.deepEqual(plain(h.splitCycles(readings, brief).map((part) => part.samples.length)), [2, 0, 2]);
  assert.equal(h.burn(readings, DAY, brief).points, 1 + 1);
  // An early reset before the shown range still tells where its pace starts.
  assert.deepEqual(plain(h.splitCycles(readings.slice(2), known).map((part) => [part.at, part.early])), [[T0 + HOUR + 1800, true]]);
});

test("one missing reading splits the line, in both resolutions", () => {
  const samples = [0, 1, 2, 4, 5, 9].map((i) => sample(T0 + i * STEP, i));
  assert.deepEqual(plain(h.splitGaps(samples, STEP).map((part) => part.map((entry) => entry.used))), [[0, 1, 2], [4, 5], [9]]);
  // A reading taken at startup is off the grid but does not leave a hole.
  assert.equal(h.splitGaps([sample(T0 + 400, 1), sample(T0 + 900, 2), sample(T0 + 1800, 3)], STEP).length, 1);
  // With hourly rows the last reading of an hour can be 105 minutes after the previous one.
  assert.equal(h.splitGaps([sample(T0, 1), sample(T0 + HOUR + 2700, 2)], HOUR).length, 1);
  assert.equal(h.splitGaps([sample(T0 + 2700, 1), sample(T0 + 2 * HOUR, 2)], HOUR).length, 2);
});

test("even pace runs from the cycle start to the reset, or from an early reset", () => {
  const reset = T0 + WEEK, line = h.paceLine(reset, WEEK, null);
  near(h.paceAt(line, T0), 0);
  near(h.paceAt(line, T0 + WEEK / 2), 50);
  near(h.paceAt(line, reset + DAY), 100);
  const restarted = h.paceLine(reset, WEEK, { at: T0 + 5 * DAY, used: 20 });
  near(h.paceAt(restarted, T0 + 5 * DAY), 20);
  near(h.paceAt(restarted, T0 + 6 * DAY), 60);
  assert.equal(h.paceLine(null, WEEK, null), null);
  assert.equal(h.paceLine(reset, null, null), null);
});

test("burn counts across resets and stays within the lookback", () => {
  const reset = T0 + DAY;
  const flat = run(T0, 97, (i) => i / 4, reset + WEEK);
  assert.deepEqual(plain(h.burn(flat, 12 * HOUR)), { points: 12, span: 12 * HOUR, count: 49, first: T0 + 12 * HOUR });
  // 90 to 96, a regular reset, then up to 4: ten points in total.
  const across = [sample(T0, 90, T0 + 1800), sample(T0 + 900, 96, T0 + 1800), sample(T0 + 1800, 1, T0 + WEEK), sample(T0 + 2700, 4, T0 + WEEK)];
  assert.equal(h.burn(across, DAY).points, 6 + 1 + 3);
  // What an early reset left over is unknown, so its first value does not count as burned.
  const early = [sample(T0, 90, reset), sample(T0 + 900, 30, reset), sample(T0 + 1800, 32, reset)];
  assert.equal(h.burn(early, DAY).points, 2);
  assert.equal(h.burn([], DAY), null);
});

test("no forecast from too little data, and it says when one will come", () => {
  const reset = T0 + 6 * DAY;
  const one = h.forecast(run(T0, 1, () => 21, reset), reset, WEEK, STEP);
  assert.deepEqual(plain(one), { ready: false, readyAt: T0 + DAY });
  assert.equal(h.forecast(run(T0, 90, (i) => i / 4, reset), reset, WEEK, STEP).ready, false);
  assert.equal(h.forecast(run(T0, 97, (i) => i / 4, reset), reset, WEEK, STEP).ready, true);
  // Close to the reset less history is enough, but never less than an hour or four readings.
  const soon = T0 + 9 * HOUR;
  assert.equal(h.forecast(run(T0, 1, () => 21, soon), soon, WEEK, STEP).readyAt, T0 + 3 * HOUR);
  assert.equal(h.forecast(run(T0, 13, () => 21, soon), soon, WEEK, STEP).ready, true);
  const hour = T0 + 90 * 60;
  assert.equal(h.forecast(run(T0, 4, () => 21, hour), hour, WEEK, STEP).ready, false);
  // Two readings far apart are not a pace.
  const sparse = [sample(T0 - 3 * DAY, 5, reset), sample(T0, 60, reset)];
  assert.deepEqual(plain(h.forecast(sparse, reset, WEEK, STEP)), { ready: false, readyAt: T0 + 2 * STEP });
  assert.equal(h.forecast(sparse, null, WEEK, STEP), null);
  assert.equal(h.forecast(sparse, T0 - 5, WEEK, STEP), null);
});

test("the forecast extends the recent pace to the reset", () => {
  // One point an hour for a day, then four more days to go.
  const reset = T0 + 5 * DAY, samples = run(T0, 97, (i) => i / 4, reset), got = h.forecast(samples, reset, WEEK, STEP);
  near(got.rate * HOUR, 1);
  near(got.percent, 24 + 96);
  near(got.hitAt, T0 + DAY + 76 * HOUR);
  const slow = h.forecast(run(T0, 97, (i) => i / 16, reset), reset, WEEK, STEP);
  near(slow.percent, 6 + 24);
  assert.equal(slow.hitAt, null);
  // No use means a flat line, also when a value dipped.
  const idle = h.forecast(run(T0, 97, (i) => (i ? 20 : 21), reset), reset, WEEK, STEP);
  assert.deepEqual(plain([idle.rate, idle.percent]), [0, 20]);
});

// A limits response as the server builds it: above 35 days only the last reading of each hour is left.
function history(days, end, windows) {
  const step = days > 35 ? HOUR : STEP;
  return { interval_seconds: STEP, step_seconds: step, accounts: [{ id: "a", label: "Max", windows: windows.map(({ reading, ...window }) => {
    const samples = [];
    for (let at = end - days * DAY; at <= end; at += STEP) {
      if (samples.length && Math.floor(samples.at(-1)[0] / step) === Math.floor(at / step)) samples.pop();
      samples.push([at, ...reading(at)]);
    }
    return { ...window, samples };
  }) }] };
}

test("hourly readings of a long range do not change the forecast", () => {
  const end = T0 + 4 * DAY + 2 * HOUR + 2 * STEP, now = end + 60;
  const cycling = (period, used) => (at) => {
    const start = T0 + Math.floor((at - T0) / period) * period;
    return [used(at - start), start + period];
  };
  const windows = [
    // 5.5 points a quarter hour, so 100% comes 27 minutes before the reset.
    { id: "five_hour", kind: "session", label: "5-hour", reading: cycling(5 * HOUR, (age) => (5.5 * age) / STEP) },
    // Ever faster, so the result depends on where the lookback begins.
    { id: "seven_day", kind: "weekly", label: "Weekly", reading: cycling(WEEK, (age) => Math.floor(40 * (age / WEEK) ** 2)) },
  ];
  const states = (data) => plain(data.items.map((entry) => h.assess(entry, now, data.interval, end)));
  const week = states(h.normalize(history(7, end, windows))), month = states(h.normalize(history(30, end, windows)));
  assert.deepEqual(week.map((state) => state.level), ["over", "ok"]);
  near(week[0].hitAt, T0 + 95 * HOUR + (100 / 5.5) * STEP, 0);
  assert.deepEqual(month, week);
  assert.deepEqual(states(h.normalize(history(90, end, windows), history(7, end, windows))), week);
  // The graph itself keeps the hourly readings of its range.
  assert.equal(h.normalize(history(90, end, windows), history(7, end, windows)).items[0].samples.length, 90 * 24 + 1);

  // Without the second response the hourly readings must do. They take a longer
  // look back, but the warning stays and nothing waits for a forecast forever.
  for (const missing of [null, { accounts: [] }]) {
    const alone = states(h.normalize(history(90, end, windows), missing));
    assert.deepEqual(alone.map((state) => state.level), ["over", "ok"]);
    assert.ok(alone[0].span >= 3 * HOUR && alone[0].span < 4 * HOUR);
  }
});

test("a long range loads the last week again, as the shorter ones have it", () => {
  const now = T0 + 10 * HOUR + 400, week = h.loadSpans("7d", now).limits;
  assert.deepEqual(plain(week), [T0 + 10 * HOUR - WEEK, now]);
  assert.deepEqual(plain(h.loadSpans("90d", now).recent), plain(week));
  assert.deepEqual(plain(h.loadSpans("90d", now).limits), [T0 + 10 * HOUR - 90 * DAY, now]);
  for (const range of ["24h", "7d", "30d"]) assert.equal(h.loadSpans(range, now).recent, null);
  assert.deepEqual(plain(h.loadSpans("24h", now).limits), plain(week));
});

const item = (samples, extra = {}) => ({ latest: samples.at(-1) || null, samples, period: WEEK, cycles: [], ...extra });
const levelAt = (entry, now, newest = entry.latest?.at ?? 0) => h.assess(entry, now, STEP, newest).level;

test("every state of a window gets its own level", () => {
  const reset = T0 + 5 * DAY, end = T0 + DAY, day = (top) => run(T0, 97, (i) => (top * i) / 96, reset);
  assert.equal(levelAt(item(day(5)), end), "ok");
  assert.equal(levelAt(item(day(18.5)), end), "tight");
  assert.equal(levelAt(item(day(24)), end), "over");
  assert.equal(levelAt(item(day(100)), end), "full");
  assert.equal(levelAt(item(run(T0, 1, () => 21, reset)), T0 + 60), "collecting");
  assert.equal(levelAt(item(run(T0, 97, () => 0, null)), end), "unscheduled");
  assert.equal(levelAt(item(run(T0, 97, () => 40, end + 60)), end + 120), "passed");
  assert.equal(levelAt(item([]), end), "none");
  // The account went on without this window: gone. Nothing came at all: stale.
  assert.equal(levelAt(item(day(5)), end + HOUR, end + HOUR), "gone");
  assert.equal(levelAt(item(day(5)), end + HOUR, end), "stale");
  assert.equal(levelAt(item(day(5)), end + 1200, end + 900), "ok");
  // Another account goes on: a failing one is stale for a day, then it is gone.
  const beside = (age) => h.assess(item(day(5)), end + age, STEP, end, end + age);
  assert.equal(beside(DAY).level, "stale");
  assert.deepEqual(plain([beside(DAY + STEP).level, beside(DAY + STEP).login]), ["gone", true]);
});

test("only live windows carry a pace, and an early reset restarts it", () => {
  const reset = T0 + WEEK, now = T0 + 5 * DAY, samples = run(now, 1, () => 21, reset);
  const state = h.assess(item(samples), now, STEP, now);
  near(state.pace, (5 / 7) * 100);
  near(state.room * DAY, 79 / 2);
  assert.equal(state.rate, undefined);
  const early = h.assess(item(samples, { cycles: [{ ended: false, early: true, from: T0 + 4 * DAY, start: 1 }] }), now, STEP, now);
  near(early.pace, 1 + 99 / 3);
  assert.equal(h.assess(item(samples), now + HOUR, STEP, now + HOUR).pace, null);
  assert.equal(h.assess(item(samples, { period: null }), now, STEP, now).pace, null);
});

const cycle = (start, last, tokens, cost, extra = {}) => ({ from: T0, to: T0 + DAY, start, peak: last, last, usage: { tokens, cost_usd: cost, unpriced_models: [], ...extra } });

test("1% is weighed over cycles that moved at least three points", () => {
  const got = h.onePercent([cycle(0, 30, 300e6, 60), cycle(10, 20, 200e6, 40), cycle(0, 2, 999e6, 999), { ...cycle(0, 50, 1, 1), usage: null }, cycle(0, 40, 0, 0)]);
  assert.equal(got.rows.length, 2);
  near(got.tokens, 500e6 / 40);
  near(got.cost, 100 / 40);
  // Oldest first, for the bars.
  near(got.rows[0].tokens, 20e6);
  assert.equal(h.onePercent([cycle(10, 12.9, 5, 5)]), null);
  assert.equal(h.onePercent([cycle(10, 13, 6, null)]).tokens, 2);
  assert.equal(h.onePercent([]), null);
});

test("a cycle with an unpriced model keeps its tokens and leaves the money out", () => {
  const partly = cycle(0, 10, 300, 20, { unpriced_models: ["glm", "kimi"] });
  // 20 dollars bought only a part of the ten points, so they say nothing about one.
  assert.deepEqual(plain(h.onePercent([partly])), { rows: [{ from: T0, to: T0 + DAY, delta: 10, tokens: 30, cost: null, unpriced: ["glm", "kimi"] }], tokens: 30, cost: null, unpriced: ["glm", "kimi"] });
  // The money then comes from the fully priced cycles alone.
  const got = h.onePercent([cycle(0, 10, 100, null, { unpriced_models: ["glm"] }), partly, cycle(0, 20, 200, 60)]);
  near(got.tokens, 600 / 40);
  near(got.cost, 3);
  assert.deepEqual(plain(got.unpriced), ["glm", "kimi"]);
  assert.equal(h.onePercent([cycle(0, 10, 100, null)]).cost, null);
});

test("cycle rows know their real bounds and what the readings miss", () => {
  const entry = (from, to, reset, extra) => ({ from, to, reset, ended: true, early: false, start: 0, peak: 50, last: 50, usage: null, ...extra });
  const cycles = [
    entry(T0 + 10 * DAY, T0 + 11 * DAY, T0 + 14 * DAY, { ended: false, early: true }),
    entry(T0 + 7 * DAY, T0 + 10 * DAY - STEP, T0 + 14 * DAY),
    entry(T0 + 3 * DAY, T0 + 6 * DAY, T0 + 7 * DAY),
  ];
  const [open, cut, partial] = h.cycleBounds({ cycles, period: WEEK }, STEP);
  assert.deepEqual(plain([open.start, open.end, open.earlyStop]), [T0 + 10 * DAY, null, false]);
  assert.deepEqual(plain([cut.start, cut.end, cut.cutShort, cut.earlyStop, cut.lateStart]), [T0 + 7 * DAY, T0 + 10 * DAY, true, false, false]);
  assert.deepEqual(plain([partial.start, partial.end, partial.cutShort, partial.earlyStop, partial.lateStart]), [T0, T0 + 7 * DAY, false, true, true]);
  const [open2] = h.cycleBounds({ cycles: [entry(T0, T0 + DAY, null)], period: null }, STEP);
  assert.deepEqual(plain([open2.start, open2.end, open2.earlyStop]), [T0, T0 + DAY, false]);
  // Unused overnight, a 5-hour limit starts with its first use, not with the first unused reading.
  const night = (peak) => h.cycleBounds({ cycles: [entry(T0, T0 + 13 * HOUR, T0 + 14 * HOUR, { peak })], period: 5 * HOUR }, STEP)[0];
  assert.deepEqual(plain([night(50).start, night(50).end, night(50).lateStart]), [T0 + 9 * HOUR, T0 + 14 * HOUR, false]);
  assert.equal(night(0).start, T0);
});

test("model shares use money only when every model has a price", () => {
  const models = [{ model: "a", tokens: 900, cost_usd: 1 }, { model: "b", tokens: 100, cost_usd: 3 }];
  const byCost = h.modelShares({ cost_usd: 4, unpriced_models: [], models });
  assert.deepEqual(plain([byCost.priced, byCost.rows.map((row) => [row.model, row.share])]), [true, [["b", 0.75], ["a", 0.25]]]);
  const byTokens = h.modelShares({ cost_usd: 4, unpriced_models: ["a"], models });
  assert.deepEqual(plain([byTokens.priced, byTokens.rows.map((row) => row.model)]), [false, ["a", "b"]]);
  const many = h.modelShares({ cost_usd: null, models: [5, 4, 3, 2, 1].map((tokens, i) => ({ model: `m${i}`, tokens })) });
  assert.deepEqual(plain(many.rows.map((row) => row.model)), ["m0", "m1", "m2", null]);
  near(many.rows[3].share, 3 / 15);
  assert.deepEqual(plain(h.modelShares(null).rows), []);
});

test("the heatmap averages by local weekday and hour from the first traffic on", () => {
  const buckets = Array.from({ length: 21 * 24 }, (_, i) => (T0 + i * HOUR) * 1000), utc = (ms) => [(new Date(ms).getUTCDay() + 6) % 7, new Date(ms).getUTCHours()];
  const values = buckets.map(() => 0);
  values[7 * 24 + 9] = 100; // Monday 09:00 in week two is the first traffic.
  values[14 * 24 + 9] = 300;
  values[14 * 24 + 34] = 50; // Tuesday 10:00 in week three.
  const heat = h.heatBuckets(buckets, values, utc);
  assert.equal(heat.since, buckets[7 * 24 + 9]);
  // The empty first week does not dilute the averages.
  assert.deepEqual(plain(heat.cells[0][9]), { sum: 400, hours: 2, mean: 200 });
  assert.equal(heat.cells[1][10].mean, 25);
  assert.equal(heat.cells[0][8].hours, 1);
  assert.deepEqual(plain([heat.max, heat.total, heat.peak]), [200, 450, [0, 9]]);
  assert.equal(h.heatBuckets(buckets, buckets.map(() => 0), utc).peak, null);
  assert.equal(h.heatBuckets([], [], utc).peak, null);
  // The default slot is local time with Monday first.
  const local = new Date(2026, 11, 20, 23, 0).getTime();
  assert.equal(h.heatBuckets([local], [5]).cells[6][23].sum, 5);
});

test("the heatmap leaves out the hour that is still running", () => {
  const now = T0 + 10 * HOUR + 300, utc = (ms) => [(new Date(ms).getUTCDay() + 6) % 7, new Date(ms).getUTCHours()];
  for (const [range, weeks] of [["7d", 4], ["90d", 12]]) {
    const [from, to] = h.loadSpans(range, now).heat, buckets = Array.from({ length: (to - from) / HOUR }, (_, i) => (from + i * HOUR) * 1000);
    assert.equal(to, T0 + 10 * HOUR);
    // Every slot has the same number of whole hours, the current one included.
    const { cells } = h.heatBuckets(buckets, buckets.map(() => 60), utc);
    assert.ok(cells.flat().every((cell) => cell.hours === weeks && cell.mean === 60));
  }
});

test("heat levels keep small hours visible next to a huge one", () => {
  assert.deepEqual([0, 1, 4, 16, 36, 64, 100].map((value) => h.heatLevel(value, 100)), [0, 1, 1, 2, 3, 4, 5]);
  assert.equal(h.heatLevel(5, 0), 0);
});

test("the plot ends at the furthest reset that fits", () => {
  const now = T0 + 30 * DAY, from = now - WEEK;
  assert.deepEqual(plain(h.chartDomain(from, now, T0, now - 5 * DAY, [now + HOUR, now + 2 * DAY])), [from, now + 2 * DAY]);
  // A reset beyond the shown length only gets a short outlook.
  assert.deepEqual(plain(h.chartDomain(now - DAY, now, T0, now - DAY, [now + 3 * DAY])), [now - DAY, now + 0.2 * DAY]);
  assert.deepEqual(plain(h.chartDomain(from, now, T0, null, [])), [from, now]);
  // On day one a long range starts with the current cycle instead of empty months.
  const [begin] = h.chartDomain(now - 90 * DAY, now, now - 60, now - 6 * DAY, [now + DAY]);
  assert.ok(begin < now - 6 * DAY && begin > now - 7 * DAY);
  assert.equal(h.chartDomain(from, now, now - 60, null, [])[0], from);
});

const scale = (from, to, width) => (at) => Math.min(width, Math.max(0, ((at - from) / (to - from)) * width));
const parts = (entry) => ({ ...entry, parts: h.splitCycles(entry.samples) });

test("reset marks: early ones stay apart, dense ones thin out, shared ones merge", () => {
  const reset = T0 + 2 * DAY, now = T0 + 3 * DAY, x = scale(T0, now, 600);
  const weekly = [...run(T0, 96, () => 60, reset), ...run(T0 + DAY, 96, () => 5, reset), ...run(reset, 96, () => 1, reset + WEEK)];
  const one = parts(item(weekly, { state: { reset: reset + WEEK, level: "ok" } })), two = parts(item(weekly.map((entry) => ({ ...entry })), { state: { reset: reset + WEEK, level: "ok" } }));
  const marks = h.resetMarks([one, two], x, T0, now);
  assert.deepEqual(plain(marks.map((mark) => [mark.at, mark.early, mark.next, mark.minor, mark.events.length])),
    [[T0 + DAY, true, false, false, 2], [reset, false, false, false, 2], [reset + WEEK, false, true, false, 2]]);
  assert.deepEqual(plain([marks[0].events[0].from, marks[0].events[0].to]), [60, 5]);
  const hourly = parts(item(Array.from({ length: 288 }, (_, i) => sample(T0 + i * STEP, i % 4, T0 + (Math.floor(i / 4) + 1) * HOUR)), { state: { reset: null, level: "ok" } }));
  assert.equal(h.resetMarks([hourly], x, T0, now).length, 0);
  // An unused window reports a later reset time on every reading. None of them is a reset.
  const unused = parts(item(Array.from({ length: 96 }, (_, i) => sample(T0 + i * STEP, 0, T0 + i * STEP + 5 * HOUR)), { state: { reset: null, level: "ok" } }));
  assert.equal(h.resetMarks([unused], x, T0, now).length, 0);
  const wide = h.resetMarks([hourly], scale(T0, now, 72 * 30), T0, now);
  assert.equal(wide.length, 71);
  assert.ok(wide.every((mark) => mark.minor));
});

test("the even-pace ramp is cut at the plot's edge instead of squeezed into it", () => {
  const reset = T0 + WEEK, now = T0 + 3 * DAY, from = now - DAY, to = now + DAY / 5;
  const entry = parts(item(run(from, 97, () => 40, reset), { state: { reset, level: "ok", line: h.paceLine(reset, WEEK, null) } }));
  const { ramps } = h.paceRamps([entry], scale(from, to, 900), from, to);
  assert.equal(ramps.length, 1);
  assert.deepEqual([ramps[0].start, ramps[0].end], [from, to]);
  near(ramps[0].from, (2 / 7) * 100);
  near(ramps[0].to, (3.2 / 7) * 100);
  // The limit most at risk gets the ramp.
  const risky = { ...entry, state: { ...entry.state, level: "over" } };
  assert.equal(h.paceRamps([entry, risky], scale(from, to, 900), from, to).lead, risky);
  assert.equal(h.paceRamps([{ ...entry, state: { ...entry.state, line: null } }], scale(from, to, 900), from, to), null);
});

test("ticks sit on local hours, days and Mondays", () => {
  const east = () => 3 * HOUR, ticks = (from, to, width) => h.timeTicks(from, to, width, east);
  const day = ticks(T0, T0 + DAY, 600);
  assert.equal(day.step, 3 * HOUR);
  assert.ok(day.ticks.every((at) => (at + 3 * HOUR) % (3 * HOUR) === 0 && at >= T0 && at <= T0 + DAY));
  assert.deepEqual(plain(ticks(T0, T0 + 3 * DAY, 300).ticks), [1, 2, 3].map((n) => T0 + n * DAY - 3 * HOUR));
  const month = ticks(T0, T0 + 30 * DAY, 500);
  assert.equal(month.step, WEEK);
  assert.ok(month.ticks.every((at) => new Date((at + 3 * HOUR) * 1000).getUTCDay() === 1));
});

test("a window keeps its color slot when others come and go", () => {
  const first = h.assignSlots(["a", "b"]);
  assert.deepEqual(plain([...first]), [["a", 0], ["b", 1]]);
  assert.deepEqual(plain([...h.assignSlots(["c", "b"], [...first])]), [["a", 0], ["b", 1], ["c", 2]]);
});

test("restores a saved view and rejects unknown values", () => {
  assert.deepEqual(plain(h.sanitizeView({ range: "90d", table: true, cyclesOf: "a/b", slots: [["a", 1], ["b", 99], "x", [3, 1]] })), { range: "90d", table: true, cyclesOf: "a/b", slots: [["a", 1]] });
  assert.deepEqual(plain(h.sanitizeView({ range: "toString", table: 1, cyclesOf: 5 })), plain(h.sanitizeView(null)));
});

test("formats spans, percentages and rounded estimates", () => {
  const en = h.translate("en", "units"), zh = h.translate("zh-CN", "units");
  assert.deepEqual([30, 60, 29 * 60, 3 * HOUR, 15 * HOUR + 29 * 60, DAY + 4 * HOUR + 59 * 60, 2 * DAY].map((value) => h.spanText(value, en)), ["<1m", "1m", "29m", "3h", "15h 29m", "1d 4h", "2d"]);
  assert.equal(h.spanText(DAY + 4 * HOUR, zh), "1天4小时");
  assert.deepEqual([21, 21.04, 21.25, 0, null].map(h.percentText), ["21%", "21%", "21.3%", "0%", "—"]);
  assert.deepEqual([0.001, 0.254].map(h.shareText), ["<1%", "25%"]);
  assert.equal(h.roundTime(T0 + 3 * HOUR + 500, T0), T0 + 3 * HOUR + 900);
  assert.equal(h.roundTime(T0 + 2 * DAY + 1900, T0), T0 + 2 * DAY + HOUR);
  assert.deepEqual([617.38, 0.0456, 9.96].map(h.rough), [620, 0.046, 10]);
});

test("the CSV lists each reading once, in time order, with both times in UTC", () => {
  const a = { accountName: "=Max", label: "Weekly", id: "seven_day", samples: [sample(T0 - 900, 1), sample(T0, 21, T0 + DAY), sample(T0 + 900, 22.5)] };
  const b = { accountName: "Pro", label: "5-hour", id: "session", samples: [sample(T0, 3)] };
  assert.equal(usage.buildCSV(h.csvRows([a, b], T0)), ["time_utc,account,window,window_id,used_percent,resets_at_utc",
    "2026-12-14T00:00:00.000Z,'=Max,Weekly,seven_day,21,2026-12-15T00:00:00.000Z", "2026-12-14T00:00:00.000Z,Pro,5-hour,session,3,",
    "2026-12-14T00:15:00.000Z,'=Max,Weekly,seven_day,22.5,", ""].join("\r\n"));
});

test("both languages have the same strings with the same placeholders", () => {
  const { en, "zh-CN": zh } = h.STRINGS, holes = (text) => [...text.matchAll(/\{\d\}/g)].map(String).sort().join();
  assert.deepEqual(Object.keys(zh).sort(), Object.keys(en).sort());
  for (const key of Object.keys(en)) assert.equal(holes(zh[key]), holes(en[key]), key);
});

test("the script never builds markup from text and the styles respect reduced motion", () => {
  assert.doesNotMatch(read("limits.js"), /innerHTML|outerHTML|insertAdjacentHTML|document\.write/);
  assert.match(read("limits.css"), /@media \(prefers-reduced-motion: reduce\) \{\s*\.cpa-l \*[^}]*animation: none !important/);
});
