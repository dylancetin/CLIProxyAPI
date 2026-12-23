(() => {
  "use strict";

  // usage.js leaves its helpers here for this script only. Taking them also
  // removes them, because the request function carries the management key.
  const kit = globalThis.__cpaPageKit;
  delete globalThis.__cpaPageKit;
  if (!kit) return;
  const { num, round, clamp, fx, floorTo, linearScale, linePath, areaPath, barPath, compact, usd, slotStyle, SLOTS } = kit;

  // Times in this file are unix seconds, like the limits response.
  const HOUR = 3600;
  const DAY = 24 * HOUR;
  const WEEK = 7 * DAY;
  const RANGES = { "24h": DAY, "7d": WEEK, "30d": 30 * DAY, "90d": 90 * DAY };
  // Above this length (limitThinAfter in internal/usagestore) the server returns
  // only the last reading of each hour.
  const THINNED = 35 * DAY;
  // Up to JITTER a reset time counts as unchanged; a fall by DROP points is a reset.
  const JITTER = 600;
  const DROP = 5;
  const MIN_READINGS = 4;
  const TIGHT = 90;
  const MIN_DELTA = 3;
  const HEAT_LEVELS = 5;
  // Worst first; levels that are not listed carry no verdict.
  const RISK = ["full", "over", "tight", "ok"];

  const finite = (value) => (typeof value === "number" && Number.isFinite(value) ? value : null);
  const list = (value) => (Array.isArray(value) ? value : []);

  function periodOf(window) {
    if (window?.kind === "weekly") return WEEK;
    if (window?.kind === "monthly") return 30 * DAY;
    const match = /^(\d+)-(minute|hour|day)$/i.exec(window?.label || "");
    return match && Number(match[1]) > 0 ? Number(match[1]) * { minute: 60, hour: HOUR, day: DAY }[match[2].toLowerCase()] : null;
  }

  const toSample = (at, used, reset) => ({ at, used: clamp(used, 0, 100), reset: finite(reset) });

  // recent is a second response for the last days in full detail. Its windows
  // are kept beside the thinned ones, for everything that looks at the present.
  function normalize(response, recent = null) {
    const interval = num(response?.interval_seconds) || 900, step = num(response?.step_seconds) || interval;
    const detailed = new Map(recent ? normalize(recent).items.map((item) => [item.key, item]) : []);
    const accounts = list(response?.accounts).filter((account) => account && typeof account === "object");
    const labels = accounts.map((account) => String(account.label || account.provider || account.id || ""));
    const items = accounts.flatMap((account, i) => {
      const id = String(account.id ?? "");
      const name = labels.indexOf(labels[i]) === labels.lastIndexOf(labels[i]) ? labels[i] : `${labels[i]} #${id.slice(-4)}`;
      return list(account.windows).filter((window) => window && typeof window === "object").map((window) => {
        const samples = list(window.samples).filter((row) => Array.isArray(row) && finite(row[0]) != null && finite(row[1]) != null)
          .map((row) => toSample(...row)).sort((a, b) => a.at - b.at);
        const latest = finite(window.latest?.at) != null && finite(window.latest?.used_percent) != null
          ? toSample(window.latest.at, window.latest.used_percent, window.latest.resets_at) : samples.at(-1) || null;
        const cycles = list(window.cycles).filter((cycle) => finite(cycle?.observed_from) != null && finite(cycle?.observed_to) != null).map((cycle) => ({
          reset: finite(cycle.resets_at), ended: cycle.ended === true, early: cycle.early_reset === true, from: cycle.observed_from, to: cycle.observed_to,
          start: num(cycle.start_percent), peak: num(cycle.peak_percent), last: num(cycle.last_percent),
          usage: cycle.usage && typeof cycle.usage === "object" ? cycle.usage : null,
        })).sort((a, b) => b.from - a.from);
        const label = String(window.label || window.id || ""), key = `${id}/${window.id}`;
        return {
          key, step, recent: detailed.get(key) || null, id: String(window.id ?? ""), account: id, accountName: name, provider: String(account.provider ?? ""),
          label, name: accounts.length > 1 ? `${name} · ${label}` : label, period: periodOf(window), latest, samples, cycles,
        };
      });
    });
    return { interval, step, first: finite(response?.first_sample_at), items };
  }

  // Splits readings into limit cycles by the rules of splitLimitCycles in
  // internal/usagestore, whose testdata/limit_cycles.json both must pass. The
  // server lists only the newest cycles, so `known` (newest first) settles those
  // and the rules cover older readings. `at` is when a cycle began, null if that
  // was before the readings, and `before` the last percentage of the previous one.
  function splitCycles(samples, known = []) {
    const cycles = [], settled = samples.length ? known.filter((entry) => entry.to >= samples[0].at).reverse() : [];
    let cycle = null, stale = -Infinity;
    const began = (at) => cycle && (cycle.reset != null && at >= cycle.reset ? Math.max(cycle.reset, cycle.to) : at);
    for (const sample of samples) {
      if (settled.length && sample.at >= settled[0].from) break;
      const due = cycle?.reset ?? null, onTime = due != null && sample.at >= due - JITTER;
      const moved = due != null && sample.reset != null && sample.reset > due + JITTER, dropped = !!cycle && cycle.last - sample.used >= DROP;
      // An unused window has no fixed end: its reset time slides along with every
      // reading. After a reset it may also have none at all until the next use.
      if (!cycle || (moved ? onTime || cycle.peak > 0 : dropped || (due != null && sample.at >= due && sample.reset == null))) {
        cycle = { samples: [], reset: null, early: dropped && !moved && due != null && !onTime, at: began(sample.at), before: cycle && cycle.last, start: sample.used, peak: 0 };
        // The old reset time can be reported once more just after the reset.
        stale = onTime ? due + JITTER : -Infinity;
        cycles.push(cycle);
      }
      cycle.samples.push(sample);
      if (sample.reset != null && sample.reset > stale) cycle.reset = sample.reset;
      Object.assign(cycle, { to: sample.at, last: sample.used, peak: Math.max(cycle.peak, sample.used) });
    }
    for (const { from, to, reset, early, start, peak, last } of settled) {
      cycle = { samples: samples.filter((sample) => sample.at >= from && sample.at <= to), reset, early, at: began(from) ?? (early ? from : null), before: cycle && cycle.last, start, peak, to, last };
      cycles.push(cycle);
    }
    return cycles;
  }

  // Readings belong together only while no step between them is missing.
  function splitGaps(samples, step) {
    const runs = [];
    for (const sample of samples) {
      const last = runs.at(-1)?.at(-1);
      if (last && Math.floor(sample.at / step) - Math.floor(last.at / step) <= 1) runs.at(-1).push(sample);
      else runs.push([sample]);
    }
    return runs;
  }

  // The straight line that uses a limit up exactly at its reset. After an early
  // reset it starts over from there, since the reset time stayed the same.
  function paceLine(reset, period, early) {
    if (reset == null || (!early && !period)) return null;
    const line = early ? { start: early.at, base: early.used, reset } : { start: reset - period, base: 0, reset };
    return line.start < reset ? line : null;
  }

  const paceAt = (line, at) => line.base + (100 - line.base) * clamp((at - line.start) / (line.reset - line.start), 0, 1);

  const lookbackOf = (period) => clamp((period || WEEK) / 7, HOUR, WEEK);

  // Points burned over the last readings, counted across resets.
  function burn(samples, lookback, known) {
    if (!samples.length) return null;
    const end = samples.at(-1);
    let from = 0;
    while (from + 1 < samples.length && samples[from + 1].at <= end.at - lookback) from++;
    const recent = samples.slice(from);
    const points = splitCycles(recent, known).filter((cycle) => cycle.samples.length).reduce((sum, cycle, i) => {
      const first = cycle.samples[0].used;
      // How far an early reset fell back is unknown, so only later use counts.
      return sum + cycle.samples.at(-1).used - first + (i && !cycle.early ? first : 0);
    }, 0);
    return { points: Math.max(0, points), span: end.at - recent[0].at, count: recent.length, first: recent[0].at };
  }

  // Extends the recent pace to the reset. The further away the reset is, the
  // more history it takes, up to one full lookback. That always has room for
  // enough readings, even when they are step seconds apart.
  function forecast(samples, reset, period, step, known) {
    const lookback = Math.max(lookbackOf(period), (MIN_READINGS - 1) * step), recent = burn(samples, lookback, known), end = samples.at(-1);
    if (!recent || reset == null || end.at >= reset) return null;
    const needed = Math.max(HOUR, Math.min(lookback, (reset - recent.first) / 3));
    if (recent.span < needed || recent.count < MIN_READINGS) {
      return { ready: false, readyAt: Math.max(recent.first + needed, end.at + Math.max(1, MIN_READINGS - recent.count) * step) };
    }
    const rate = recent.points / recent.span, percent = end.used + rate * (reset - end.at);
    return { ready: true, rate, span: recent.span, percent, hitAt: percent >= 100 ? end.at + (100 - end.used) / rate : null };
  }

  // newest is the latest reading of the same account: a window that stopped
  // appearing while the others go on is gone, not late. An account can also just
  // be failing for a while, so it is gone only a day behind anyNewest.
  function assess(item, now, interval, newest, anyNewest = newest) {
    const { latest, samples, period, cycles, step = interval } = item.recent || item;
    if (!latest) return { level: "none" };
    const current = cycles.find((cycle) => !cycle.ended);
    const pace = paceLine(latest.reset, period, current?.early ? { at: current.from, used: current.start } : null);
    const left = latest.reset == null ? null : latest.reset - now;
    const state = { used: latest.used, at: latest.at, reset: latest.reset, left, pace: pace && paceAt(pace, now), line: pace };
    if (newest - latest.at > 2 * interval) return { ...state, level: "gone", pace: null };
    if (anyNewest - latest.at > DAY) return { ...state, level: "gone", login: true, pace: null };
    if (now - latest.at > 3 * interval) return { ...state, level: "stale" };
    if (left != null && left <= 0) return { ...state, level: "passed", pace: null };
    if (latest.used >= 100) return { ...state, level: "full" };
    if (left == null) return { ...state, level: "unscheduled" };
    const next = forecast(samples.length ? samples : [latest], latest.reset, period, step, cycles);
    const room = (100 - latest.used) / left;
    if (!next?.ready) return { ...state, room, readyAt: next?.readyAt ?? null, level: "collecting" };
    return { ...state, ...next, room, level: next.hitAt != null ? "over" : next.percent >= TIGHT ? "tight" : "ok" };
  }

  // Tokens and API-price value behind each percentage point. The sums weigh long
  // cycles more, so rounding of the percentages matters less. A cycle with an
  // unpriced model has no value: its points also paid for what has no price.
  function onePercent(cycles) {
    const rows = cycles.filter((cycle) => cycle.last - cycle.start >= MIN_DELTA && num(cycle.usage?.tokens) > 0).map((cycle) => {
      const delta = cycle.last - cycle.start, unpriced = list(cycle.usage.unpriced_models), cost = unpriced.length ? null : finite(cycle.usage.cost_usd);
      return { from: cycle.from, to: cycle.to, delta, tokens: cycle.usage.tokens / delta, cost: cost == null ? null : cost / delta, unpriced };
    });
    if (!rows.length) return null;
    const mean = (field) => {
      const known = rows.filter((row) => row[field] != null), delta = known.reduce((sum, row) => sum + row.delta, 0);
      return delta ? known.reduce((sum, row) => sum + row[field] * row.delta, 0) / delta : null;
    };
    return { rows: rows.reverse(), tokens: mean("tokens"), cost: mean("cost"), unpriced: [...new Set(rows.flatMap((row) => row.unpriced))] };
  }

  // Adds the real bounds of each cycle and what the readings miss of it. The
  // server counts the unused time before a cycle's first use as part of it.
  function cycleBounds(item, interval) {
    return item.cycles.map((cycle, i) => {
      const next = item.cycles[i - 1], due = cycle.early || cycle.reset == null || !item.period ? cycle.from : cycle.reset - item.period;
      const start = cycle.peak > 0 && due - cycle.from > item.period / 20 ? due : Math.min(cycle.from, due);
      const end = cycle.ended ? Math.max(cycle.to, Math.min(cycle.reset ?? Infinity, next?.from ?? (cycle.reset == null ? cycle.to : Infinity))) : null;
      return {
        ...cycle, start, end, cutShort: !!next?.early,
        lateStart: cycle.from - start > Math.max(HOUR, (item.period || 0) / 20), earlyStop: end != null && end - cycle.to > 2 * interval,
      };
    });
  }

  // Money compares models better than tokens, but only when every model has a price.
  function modelShares(usage, keep = 3) {
    const priced = num(usage?.cost_usd) > 0 && !list(usage?.unpriced_models).length;
    const rows = list(usage?.models).map((row) => ({ model: String(row?.model ?? ""), value: num(priced ? row?.cost_usd : row?.tokens) }))
      .filter((row) => row.value > 0).sort((a, b) => b.value - a.value);
    const total = rows.reduce((sum, row) => sum + row.value, 0);
    const kept = rows.length > keep + 1 ? rows.slice(0, keep) : rows, rest = rows.slice(kept.length).reduce((sum, row) => sum + row.value, 0);
    return { priced, rows: [...kept, ...(rest ? [{ model: null, value: rest }] : [])].map((row) => ({ ...row, share: row.value / total })) };
  }

  const localSlot = (ms) => {
    const date = new Date(ms);
    return [(date.getDay() + 6) % 7, date.getHours()];
  };

  // Averages hourly values per weekday (Monday first) and hour. Leading empty
  // hours are from before tracking began and would only dilute the averages.
  function heatBuckets(buckets, values, slotOf = localSlot) {
    const cells = Array.from({ length: 7 }, () => Array.from({ length: 24 }, () => ({ sum: 0, hours: 0, mean: 0 })));
    const first = values.findIndex((value) => value > 0);
    if (first < 0) return { cells, since: null, max: 0, total: 0, peak: null };
    for (let i = first; i < buckets.length; i++) {
      const [day, hour] = slotOf(buckets[i]), cell = cells[day][hour];
      cell.sum += num(values[i]);
      cell.hours++;
    }
    let total = 0, peak = [0, 0];
    cells.forEach((row, day) => row.forEach((cell, hour) => {
      cell.mean = cell.hours ? cell.sum / cell.hours : 0;
      total += cell.sum;
      if (cell.mean > cells[peak[0]][peak[1]].mean) peak = [day, hour];
    }));
    return { cells, since: buckets[first], max: cells[peak[0]][peak[1]].mean, total, peak };
  }

  // A square root keeps one huge hour from washing out all the others.
  const heatLevel = (value, max) => (value > 0 && max > 0 ? clamp(Math.ceil(Math.sqrt(value / max) * HEAT_LEVELS - 1e-9), 1, HEAT_LEVELS) : 0);

  // The plot ends at the furthest reset that fits, so a forecast can run into it.
  // While recording is younger than the range, it starts with the limit's cycle.
  function chartDomain(from, now, first, cycleStart, resets) {
    const begin = first != null && first > from && cycleStart != null ? Math.max(from, Math.min(first, cycleStart) - (now - cycleStart) * 0.03) : from;
    const room = now - begin, fits = resets.filter((reset) => reset > now && reset - now <= room);
    return [begin, fits.length ? Math.max(...fits) : resets.some((reset) => reset > now) ? now + room * 0.2 : now];
  }

  function timeTicks(from, to, width, offsetOf, minGap = 64) {
    const steps = [1, 2, 3, 6, 12, 24, 48, 168, 336, 672].map((hours) => hours * HOUR);
    const step = steps.find((candidate) => (candidate / (to - from)) * width >= minGap) || steps.at(-1);
    // Day 4 of the epoch was a Monday, so longer steps start on Mondays.
    const shift = step >= WEEK ? 4 * DAY : 0, ticks = [];
    for (let local = Math.ceil((from + offsetOf(from) - shift) / step) * step + shift; ; local += step) {
      const guess = local - offsetOf(local), at = local - offsetOf(guess);
      if (at > to) return { step, ticks };
      if (at >= from) ticks.push(at);
    }
  }

  // Marks of all shown limits; several limits resetting together share one.
  function resetMarks(items, x, from, now) {
    const marks = [];
    for (const item of items) {
      const events = item.parts.filter((cycle) => cycle.at != null && cycle.at >= from).map((cycle) => ({ at: cycle.at, early: cycle.early, from: cycle.before, to: cycle.start, item }));
      const regular = events.filter((event) => !event.early);
      // Short windows reset so often that their marks would cover the plot.
      const gap = regular.length > 1 ? (x(regular.at(-1).at) - x(regular[0].at)) / (regular.length - 1) : Infinity;
      marks.push(...events.filter((event) => event.early || gap >= 16).map((event) => ({ ...event, minor: !event.early && gap < 60 })));
      if (item.state.reset > now && item.state.level !== "gone") marks.push({ at: item.state.reset, next: true, item });
    }
    const groups = [];
    for (const mark of marks.sort((a, b) => a.at - b.at)) {
      const same = groups.find((group) => group.early === !!mark.early && group.next === !!mark.next && Math.abs(x(group.at) - x(mark.at)) < 5);
      if (same) {
        same.events.push(mark);
        same.minor &&= !!mark.minor;
      } else groups.push({ at: mark.at, early: !!mark.early, next: !!mark.next, minor: !!mark.minor, events: [mark] });
    }
    return groups;
  }

  // One even-pace ramp per cycle of the limit that matters most and is wide enough to read.
  function paceRamps(items, x, from, to) {
    const readable = items.filter((item) => item.state.line && x(Math.min(to, item.state.line.reset)) - x(Math.max(from, item.state.line.start)) >= 40);
    const rank = (item) => (RISK.includes(item.state.level) ? RISK.indexOf(item.state.level) : RISK.length);
    const [lead] = readable.sort((a, b) => rank(a) - rank(b) || (b.period || 0) - (a.period || 0));
    if (!lead) return null;
    const ramps = lead.parts.flatMap((cycle, i) => {
      const last = i === lead.parts.length - 1, line = last ? lead.state.line : paceLine(cycle.reset, lead.period, cycle.early ? { at: cycle.at, used: cycle.start } : null);
      if (!line) return [];
      const start = Math.max(from, line.start), end = Math.min(to, line.reset, lead.parts[i + 1]?.at ?? Infinity);
      return end > start ? [{ start, end, from: paceAt(line, start), to: paceAt(line, end), current: last }] : [];
    });
    return { lead, ramps };
  }

  // A window keeps its color for good; a new one takes the first free slot.
  function assignSlots(keys, remembered = []) {
    const memory = new Map(remembered);
    for (const key of keys) {
      if (memory.has(key)) continue;
      const taken = new Set(memory.values());
      let slot = 0;
      while (taken.has(slot) && slot < SLOTS - 1) slot++;
      memory.set(key, slot);
    }
    return memory;
  }

  const DEFAULT_VIEW = { range: "7d", table: false, cyclesOf: "", slots: [] };

  // What to request for a range, as [from, to]. The limits cover at least a week,
  // and thinned ones come with that week in full, so that the forecast does not
  // change with the shown range. The heatmap averages whole hours only.
  function loadSpans(range, now) {
    const length = RANGES[range], since = (span) => [floorTo(now - span, 900), Math.ceil(now)], hour = floorTo(now, HOUR);
    return { limits: since(Math.max(length, WEEK)), recent: length > THINNED ? since(WEEK) : null, heat: [hour - (range === "90d" ? 12 : 4) * WEEK, hour] };
  }

  function sanitizeView(raw) {
    const view = { ...DEFAULT_VIEW, slots: [] };
    if (!raw || typeof raw !== "object") return view;
    if (Object.hasOwn(RANGES, raw.range)) view.range = raw.range;
    view.table = raw.table === true;
    if (typeof raw.cyclesOf === "string") view.cyclesOf = raw.cyclesOf;
    view.slots = list(raw.slots).filter((pair) => Array.isArray(pair) && typeof pair[0] === "string" && Number.isInteger(pair[1]) && pair[1] >= 0 && pair[1] < SLOTS).slice(-SLOTS);
    return view;
  }

  function spanText(seconds, units) {
    const [d, h, m, glue] = units.split("|"), minutes = Math.floor(Math.max(0, seconds) / 60);
    if (minutes < 1) return `<1${m}`;
    const days = Math.floor(minutes / 1440), hours = Math.floor(minutes / 60) % 24, rest = minutes % 60;
    const parts = days ? [[days, d], [hours, h]] : [[hours, h], [rest, m]];
    return parts.filter(([value]) => value).map(([value, unit]) => value + unit).join(glue);
  }

  // An estimate is no better than its input: quarter hours for today, else hours.
  const roundTime = (at, now) => {
    const unit = at - now > DAY ? HOUR : 900;
    return Math.round(at / unit) * unit;
  };
  const rough = (value) => +num(value).toPrecision(2);

  const percentText = (value) => (value == null ? "—" : `${round(value, 1)}%`);
  const shareText = (share) => (share < 0.005 ? "<1%" : `${Math.round(share * 100)}%`);

  function csvRows(items, from) {
    const rows = items.flatMap((item) => item.samples.filter((sample) => sample.at >= from).map((sample) => [sample.at, item, sample]));
    const iso = (at) => (at == null ? "" : new Date(at * 1000).toISOString());
    return [["time_utc", "account", "window", "window_id", "used_percent", "resets_at_utc"], ...rows.sort((a, b) => a[0] - b[0])
      .map(([at, item, sample]) => [iso(at), item.accountName, item.label, item.id, sample.used, iso(sample.reset)])];
  }

  const STRINGS = {
    en: {
      nav: "Limits", units: "d|h|m| ", minutes: "{0} minutes", range: "Time range", since: "Recording since {0}, one reading every {1}",
      used: "used", toReset: "to reset", resets: "Resets {0}", evenPace: "Even pace", pace: "Pace", room: "Runs out above", perHour: "{0} an hour", perDay: "{0} a day",
      meter: "{0}: {1} used", basis: "Estimate from the last {0}",
      v_ok: "Lasts", v_tight: "Gets close", v_over: "Runs out", v_full: "Used up", v_collecting: "Collecting", v_unscheduled: "No reset time",
      v_passed: "Resetting", v_stale: "No fresh reading", v_gone: "Not reported", v_none: "No reading",
      s_ok: "On this pace it ends around {0}.", s_idle: "No use in the last {0}. It stays at {1}.",
      s_over: "On this pace you reach 100% around {0}, {1} before the reset.", s_full: "Available again {0}.", s_fullOpen: "No reset time was reported.",
      s_collecting: "First forecast around {0}. Running out would take more than {1}.", s_short: "Too few readings before the reset for a forecast. Running out would take more than {0}.",
      s_unscheduled: "No reset time was reported, so there is no forecast.", s_passed: "The reset time has passed. The next reading shows the new cycle.",
      s_stale: "The last reading is {0} old, so the forecast is paused.", s_gone: "Last reported {0}. The provider no longer sends this limit.", s_goneLogin: "Last read {0}. This login was removed or no longer answers.", s_none: "This limit has no readings yet.",
      h_ok: "On this pace nothing runs out before its reset.", h_tight: "On this pace {0} gets close: about {1} at the reset.", h_over: "On this pace {0} runs out around {1}, {2} before its reset.",
      h_full: "{0} is used up. It resets {1}.", h_fullOpen: "{0} is used up.", h_collecting: "Too early to say. The first forecast comes around {0}.", h_partly: "{0} is too early to call. Everything else lasts until its reset.",
      h_stale: "No fresh readings since {0}.", h_quiet: "No limit has a reset time right now.",
      history: "History", noRange: "No readings in this range.", reset: "Reset", earlyReset: "Early reset", estimate: "Forecast (estimate)", paceKey: "Even pace for {0}",
      now: "Now", started: "Recording started {0}", startedHint: "A new reading arrives every {0}, so the line grows from here.", notRecorded: "not recorded",
      estimated: "{0} (estimate)", resetEvent: "{0} reset", earlyEvent: "{0} reset early: {1} → {2}", without: "{0} without quota",
      legendHint: "Click to hide or show.", chartLabel: "Used percentage per limit over time. Arrow keys read values.", tableCap: "Showing the newest {0} rows. The CSV export has all {1}.",
      cycles: "Cycles", cyclesHint: "The highest point of each cycle, and what used it up.", noCycles: "No cycle recorded yet.", firstCycle: "The current cycle ends {0}.",
      running: "Now", peakUsed: "{0} used", unused: "{0} unused", unusedMost: "at most {0} unused", soFar: "so far", recordedFrom: "Recorded from {0}",
      average: "On average {0} stays unused ({1} finished cycles).", byCost: "Share of API-price value", byTokens: "Share of tokens", otherModels: "Other", noTraffic: "No proxy traffic recorded.",
      endedEarly: "Ended by an early reset", showAll: "Show all {0}", showLess: "Show fewer",
      value: "What 1% buys", valueHint: "Estimate from traffic through this proxy only. Use elsewhere fills the limit too, so the real value can be higher.",
      noValue: "Needs a cycle in which the limit rose by at least {0} points.", tokens: "tokens", apiValue: "at API prices", fullValue: "A full limit is worth about {0}.",
      fullTokens: "A full limit is about {0} tokens.", fromCycles: "From {0} cycles", fromCycle: "From 1 cycle", unpriced: "Not priced: {0}", perCycle: "Per cycle, oldest first", tokensTip: "{0} tokens", valueTip: "{0} at API prices",
      heat: "When you burn", heatHint: "Average tokens per hour in local time since {0}. Traffic through this proxy: {1}.", allProviders: "all providers", busiest: "Busiest: {0}, about {1} tokens an hour.",
      heatEmpty: "No proxy traffic recorded yet.", heatFailed: "Couldn't load the hourly traffic.", heatLabel: "Average tokens by weekday and hour. Arrow keys read values.", heatShare: "{0} of all tokens", less: "Less", more: "More",
      emptyTitle: "No readings yet", emptyText: "The proxy reads all subscription limits every {0} while usage tracking is on. Expect the first one around {1}.", emptyHint: "Only Claude and Codex subscription logins report limits.",
    },
    "zh-CN": {
      nav: "限额", units: "天|小时|分钟|", minutes: "{0} 分钟", range: "时间范围", since: "自 {0} 开始记录，每 {1}一次",
      used: "已用", toReset: "后重置", resets: "{0} 重置", evenPace: "匀速线", pace: "当前速度", room: "超过此速度会用完", perHour: "每小时 {0}", perDay: "每天 {0}",
      meter: "{0}：已用 {1}", basis: "根据最近 {0}估算",
      v_ok: "够用", v_tight: "接近上限", v_over: "会用完", v_full: "已用完", v_collecting: "收集中", v_unscheduled: "无重置时间",
      v_passed: "正在重置", v_stale: "没有新读数", v_gone: "不再上报", v_none: "无读数",
      s_ok: "按此速度，重置时约为 {0}。", s_idle: "最近 {0}没有使用，将停留在 {1}。",
      s_over: "按此速度，约 {0} 达到 100%，比重置早 {1}。", s_full: "{0} 恢复可用。", s_fullOpen: "未上报重置时间。",
      s_collecting: "首次预测约在 {0}。超过{1} 才会用完。", s_short: "重置前读数不足，无法预测。超过{0} 才会用完。",
      s_unscheduled: "未上报重置时间，因此没有预测。", s_passed: "重置时间已过，下一次读数将显示新周期。",
      s_stale: "最近一次读数在 {0}前，预测已暂停。", s_gone: "最后上报于 {0}，提供商已不再返回此限额。", s_goneLogin: "最后读取于 {0}，此登录已移除或不再响应。", s_none: "此限额还没有读数。",
      h_ok: "按此速度，所有限额都能用到重置。", h_tight: "按此速度，{0} 接近上限：重置时约 {1}。", h_over: "按此速度，{0} 约在 {1} 用完，比重置早 {2}。",
      h_full: "{0} 已用完，{1} 重置。", h_fullOpen: "{0} 已用完。", h_collecting: "现在下结论还太早，首次预测约在 {0}。", h_partly: "{0} 还无法判断，其余限额都能用到重置。",
      h_stale: "自 {0} 起没有新读数。", h_quiet: "目前没有限额带有重置时间。",
      history: "历史", noRange: "该时间范围内没有读数。", reset: "重置", earlyReset: "提前重置", estimate: "预测（估算）", paceKey: "{0} 的匀速线",
      now: "现在", started: "{0} 开始记录", startedHint: "每 {0}新增一次读数，曲线将从这里延伸。", notRecorded: "未记录",
      estimated: "{0}（估算）", resetEvent: "{0} 重置", earlyEvent: "{0} 提前重置：{1} → {2}", without: "{0}无额度",
      legendHint: "单击显示或隐藏。", chartLabel: "各限额已用百分比随时间的变化。方向键读取数值。", tableCap: "仅显示最新 {0} 行，CSV 导出包含全部 {1} 行。",
      cycles: "周期", cyclesHint: "每个周期的最高点，以及消耗来源。", noCycles: "还没有记录到周期。", firstCycle: "当前周期于 {0} 结束。",
      running: "当前", peakUsed: "已用 {0}", unused: "剩余 {0}", unusedMost: "最多剩余 {0}", soFar: "截至目前", recordedFrom: "自 {0} 起记录",
      average: "平均有 {0} 未使用（{1} 个已结束周期）。", byCost: "按 API 价格占比", byTokens: "按 Token 占比", otherModels: "其他", noTraffic: "没有代理流量记录。",
      endedEarly: "因提前重置而结束", showAll: "显示全部 {0} 个", showLess: "收起",
      value: "1% 值多少", valueHint: "仅根据经过此代理的流量估算。其他途径的使用也会占用限额，因此实际价值可能更高。",
      noValue: "需要一个限额至少上升 {0} 个百分点的周期。", tokens: "Token", apiValue: "按 API 价格", fullValue: "整个限额约值 {0}。",
      fullTokens: "整个限额约 {0} Token。", fromCycles: "来自 {0} 个周期", fromCycle: "来自 1 个周期", unpriced: "未定价：{0}", perCycle: "各周期，由旧到新", tokensTip: "{0} Token", valueTip: "按 API 价格 {0}",
      heat: "使用时段", heatHint: "自 {0} 起每小时平均 Token 数（本地时间）。经过此代理的流量：{1}。", allProviders: "全部提供商", busiest: "最忙：{0}，每小时约 {1} Token。",
      heatEmpty: "还没有代理流量记录。", heatFailed: "无法加载每小时流量。", heatLabel: "按星期和小时统计的平均 Token 数。方向键读取数值。", heatShare: "占全部 Token 的 {0}", less: "少", more: "多",
      emptyTitle: "还没有读数", emptyText: "启用用量统计后，代理每 {0}读取一次各订阅限额。首次读数预计在 {1} 左右。", emptyHint: "只有 Claude 和 Codex 订阅登录会上报限额。",
    },
  };
  const translate = kit.translator(STRINGS);

  const harness = globalThis.__cpaLimitsHarness;
  if (harness && typeof harness === "object") {
    Object.assign(harness, {
      periodOf, normalize, splitCycles, splitGaps, paceLine, paceAt, burn, forecast, assess, onePercent, cycleBounds, modelShares,
      heatBuckets, heatLevel, roundTime, rough, resetMarks, paceRamps, chartDomain, timeTicks, assignSlots, loadSpans, sanitizeView, spanText, percentText, shareText, csvRows, translate, STRINGS,
    });
    return;
  }

  const { root, el, svg, paint, button, segment, syncSegment, fmt, api, message } = kit;
  const t = (key, ...args) => translate(root.lang, key, ...args);
  const ICONS = {
    ok: "M5 12.5l4.5 4.5L19 7.5", tight: "M12 8v5M12 16.5v.01M12 3.5l9 16H3z", over: "M12 8v5M12 16.5v.01M12 3.5l9 16H3z",
    full: "M12 3.5a8.5 8.5 0 1 0 0 17 8.5 8.5 0 0 0 0-17M6 6l12 12", collecting: "M12 3.5a8.5 8.5 0 1 0 0 17 8.5 8.5 0 0 0 0-17M12 7.5V12l3 2",
  };

  const hidden = new Set();
  let view = sanitizeView(readStored());
  let page = null, ui = null, data = null, error = null, loading = false, allCycles = false, reveal = true;
  let loadSeq = 0, lastAttempt = 0, controller = null, timer = 0, resizer = null, hoverAt = null;

  function readStored() {
    try { return JSON.parse(localStorage.getItem("cpa-limits-view")); } catch { return null; }
  }

  const saveView = () => {
    try { localStorage.setItem("cpa-limits-view", JSON.stringify(view)); } catch { /* Optional persistence. */ }
  };

  const nowSeconds = () => Date.now() / 1000;
  const offsetOf = (at) => -new Date(at * 1000).getTimezoneOffset() * 60;
  const span = (seconds) => spanText(seconds, t("units"));
  const hm = (at) => kit.hm(at * 1000);
  const md = (at) => kit.md(at * 1000);
  const dayTime = (at) => `${md(at)}, ${hm(at)}`;
  const weekday = (at) => fmt("l-wd", { weekday: "short" }).format(at * 1000);
  // Close times read best as a weekday; the same weekday a week away would be ambiguous.
  const when = (at) => (Math.abs(at - nowSeconds()) < 6 * DAY ? `${weekday(at)} ${hm(at)}` : dayTime(at));
  const every = () => t("minutes", Math.round(data.interval / 60));
  const about = (at) => when(roundTime(at, nowSeconds()));
  const earlyBy = (state) => span(state.reset - Math.min(state.reset, roundTime(state.hitAt, nowSeconds())));
  const basis = (seconds) => (seconds < 2 * DAY ? Math.round(seconds / HOUR) + t("units").split("|")[1] : span(seconds));
  const rateText = (perSecond, slow) => t(slow ? "perDay" : "perHour", percentText(perSecond * (slow ? DAY : HOUR)));

  const limitRate = ({ room, left }) => rateText(room, left > 36 * HOUR);
  const ceilQuarter = (at) => Math.ceil(at / 900) * 900;

  async function load(quiet) {
    if (!page) return;
    const seq = ++loadSeq, now = nowSeconds(), length = RANGES[view.range];
    lastAttempt = Date.now();
    controller?.abort();
    const { signal } = (controller = new AbortController());
    loading = true;
    if (!quiet) renderState();
    try {
      const spans = loadSpans(view.range, now), get = (path, [from, to]) => api(`${path}from=${from}&to=${to}`, { signal });
      // The page works without these, only with less.
      const optional = (request) => request.catch((failure) => {
        if (failure?.name === "AbortError") throw failure;
        return null;
      });
      const [limits, recent, series] = await Promise.all([
        get("limits?", spans.limits), spans.recent && optional(get("limits?", spans.recent)),
        optional(get("series?bucket=hour&group=provider&limit=100&", spans.heat))]);
      if (seq !== loadSeq) return;
      data = { ...normalize(limits, recent), from: now - length, now, series: series && kit.densify(series), at: Date.now() };
      view.slots = [...assignSlots(data.items.map((item) => item.key), view.slots)].slice(-SLOTS);
      saveView();
      const slots = new Map(view.slots);
      for (const item of data.items) Object.assign(item, slotStyle(slots.get(item.key)));
      error = null;
    } catch (failure) {
      if (seq !== loadSeq || failure?.name === "AbortError") return;
      error = failure?.kind ? failure : { kind: "network" };
    }
    loading = false;
    render();
  }

  function set(patch, reload) {
    Object.assign(view, patch);
    saveView();
    mirrorHash();
    reveal = true;
    if (reload) load();
    render();
  }

  function mirrorHash() {
    const { path, params } = kit.parseHash(location.hash);
    if (params["cpa-page"] !== "limits") return;
    const hash = kit.buildHash(path, { ...params, "cpa-range": view.range });
    if (hash !== location.hash) history.replaceState(history.state, "", hash);
  }

  const card = (name, title, ...kids) => el("section", { class: "cpa-u-card", "aria-labelledby": `cpa-limits-${name}` }, el("h2", { id: `cpa-limits-${name}`, text: title }), ...kids);
  const muted = (text) => el("p", { class: "cpa-u-muted", text });

  function icon(level) {
    const node = svg("svg", { viewBox: "0 0 24 24", class: "cpa-l-icon", "aria-hidden": "true" });
    node.append(svg("path", { d: ICONS[level] || ICONS.collecting }));
    return node;
  }

  function tipper(host) {
    const node = el("div", { class: "cpa-u-tip", hidden: true });
    host.append(node);
    return {
      hide: () => { node.hidden = true; },
      show(x, y, ...kids) {
        const width = host.clientWidth, flip = x > width / 2;
        node.replaceChildren(...kids);
        node.style.left = flip ? "auto" : `${x + 12}px`;
        node.style.right = flip ? `${width - x + 12}px` : "auto";
        node.style.top = `${y}px`;
        node.hidden = false;
      },
    };
  }

  function buildPage() {
    ui = {};
    ui.range = segment(t("range"), Object.keys(RANGES).map((range) => [range, range]), (range) => set({ range }, true));
    ui.verdict = el("p", { class: "cpa-l-verdict" });
    ui.status = el("div", { class: "cpa-u-status", role: "status", "aria-live": "polite" });
    ui.empty = el("div", { class: "cpa-u-card cpa-l-first" });
    ui.cards = el("div", { class: "cpa-l-cards" });
    ui.tableToggle = button(kit.t("table"), () => set({ table: !view.table }));
    ui.legend = el("div", { class: "cpa-u-legend" });
    ui.plot = el("div", { class: "cpa-u-plot cpa-l-plot" });
    ui.table = el("div", { class: "cpa-u-tablewrap", tabindex: "0", role: "region", "aria-labelledby": "cpa-limits-history" });
    ui.chartCard = card("history", t("history"), ui.legend, ui.plot, ui.table);
    ui.chartCard.prepend(el("div", { class: "cpa-l-cardhead" }, ui.chartCard.firstChild,
      el("div", { class: "cpa-u-actions" }, ui.tableToggle, button(kit.t("csv"), exportCSV))));
    ui.cycles = el("div", { class: "cpa-l-stack" });
    ui.cyclesCard = card("cycles", t("cycles"), ui.cycles);
    ui.value = el("div", { class: "cpa-l-stack cpa-l-values" });
    ui.valueCard = card("value", t("value"), ui.value);
    ui.heat = el("div", { class: "cpa-l-stack" });
    ui.heatCard = card("heat", t("heat"), ui.heat);
    ui.pair = el("div", { class: "cpa-l-pair" }, ui.cyclesCard, ui.valueCard);

    let lastWidth = 0;
    resizer = new ResizeObserver(() => {
      const width = Math.round(ui?.heat.clientWidth || 0);
      if (width && width !== lastWidth && data) {
        if (!view.table) renderChart();
        renderHeat();
      }
      lastWidth = width || lastWidth;
    });
    resizer.observe(ui.heat);
    return el("section", { class: "cpa-u cpa-l", "data-cpa-owned": true, "data-cpa-page-root": true, "data-lang": root.lang, "aria-labelledby": "cpa-limits-title" },
      el("header", { class: "cpa-u-head" }, el("h1", { id: "cpa-limits-title", text: t("nav") }),
        el("div", { class: "cpa-u-toolbar" }, ui.range, button(kit.t("refresh"), () => load()))),
      ui.verdict, ui.status, ui.empty, ui.cards, ui.chartCard, ui.pair, ui.heatCard);
  }

  function render() {
    if (!ui) return;
    syncSegment(ui.range, view.range);
    ui.tableToggle.setAttribute("aria-pressed", String(view.table));
    renderState();
    if (!data || isBlocked()) return;
    assessAll();
    renderVerdict();
    renderCards();
    renderChart();
    renderCycles();
    renderValue();
    renderHeat();
  }

  const isBlocked = () => !!error && ["disabled", "nokey", "unauthorized"].includes(error.kind);

  function renderState() {
    if (!ui) return;
    const blocked = isBlocked(), bare = !data || blocked, empty = !bare && !data.items.some((item) => item.latest);
    ui.plot.classList.toggle("is-loading", loading);
    const updated = data && [kit.t("updated", fmt("time", { timeStyle: "medium" }).format(data.at)), data.first != null && t("since", dayTime(data.first), every())].filter(Boolean).join(" · ");
    const text = error ? message(error) : loading && !data ? kit.t("loading") : updated || "";
    ui.status.replaceChildren(el("p", { class: blocked ? null : error ? "cpa-u-error" : "cpa-u-muted", text }),
      ...(error && !blocked ? [button(kit.t("retry"), () => load())] : []));
    ui.status.classList.toggle("is-blocking", blocked);
    for (const node of [ui.verdict, ui.cards, ui.chartCard, ui.pair]) node.hidden = bare || empty;
    ui.heatCard.hidden = bare;
    ui.empty.hidden = !empty;
    if (empty) {
      ui.empty.replaceChildren(icon("collecting"), el("h2", { text: t("emptyTitle") }),
        el("p", { text: t("emptyText", every(), hm((Math.floor(nowSeconds() / data.interval) + 1) * data.interval)) }), muted(t("emptyHint")));
    }
  }

  function assessAll() {
    const newest = new Map();
    for (const { account, latest } of data.items) if (latest) newest.set(account, Math.max(newest.get(account) || 0, latest.at));
    for (const item of data.items) item.state = assess(item, nowSeconds(), data.interval, newest.get(item.account), Math.max(...newest.values()));
    // Limits that are gone come last everywhere.
    const gone = (item) => ["gone", "none"].includes(item.state.level);
    data.items.sort((a, b) => gone(a) - gone(b));
  }

  // The one-line answer: the worst limit decides.
  function renderVerdict() {
    const states = data.items.filter((item) => !["gone", "none"].includes(item.state.level));
    const at = (level) => states.filter((item) => item.state.level === level);
    const show = (level, key, ...args) => {
      ui.verdict.hidden = false;
      ui.verdict.dataset.level = level;
      ui.verdict.replaceChildren(icon(level), el("span", { text: t(key, ...args) }));
    };
    const [full] = at("full").sort((a, b) => (b.state.reset || Infinity) - (a.state.reset || Infinity));
    if (full) return full.state.reset ? show("full", "h_full", full.name, when(full.state.reset)) : show("full", "h_fullOpen", full.name);
    const [over] = at("over").sort((a, b) => a.state.hitAt - b.state.hitAt);
    if (over) return show("over", "h_over", over.name, about(over.state.hitAt), earlyBy(over.state));
    const [tight] = at("tight").sort((a, b) => b.state.percent - a.state.percent);
    if (tight) return show("tight", "h_tight", tight.name, percentText(Math.round(tight.state.percent)));
    const waiting = at("collecting"), stale = at("stale");
    if (stale.length) return show("collecting", "h_stale", when(Math.max(...stale.map((item) => item.state.at))));
    if (waiting.length && at("ok").length) return show("collecting", "h_partly", waiting.map((item) => item.name).join(", "));
    const ready = waiting.map((item) => item.state).filter((state) => state.readyAt != null && state.readyAt < state.reset).map((state) => state.readyAt);
    if (ready.length) return show("collecting", "h_collecting", when(ceilQuarter(Math.min(...ready))));
    if (at("ok").length) return show("ok", "h_ok");
    if (at("unscheduled").length) return show("collecting", "h_quiet");
    ui.verdict.hidden = true;
  }

  function sentence(state) {
    switch (state.level) {
      case "over": return t("s_over", about(state.hitAt), earlyBy(state));
      case "ok": case "tight": return state.rate ? t("s_ok", percentText(Math.round(state.percent))) : t("s_idle", basis(state.span), percentText(state.used));
      case "full": return state.reset == null ? t("s_fullOpen") : t("s_full", when(state.reset));
      case "collecting": return state.readyAt != null && state.readyAt < state.reset ? t("s_collecting", when(ceilQuarter(state.readyAt)), limitRate(state)) : t("s_short", limitRate(state));
      case "stale": return t("s_stale", span(nowSeconds() - state.at));
      case "gone": return t(state.login ? "s_goneLogin" : "s_gone", dayTime(state.at));
      default: return t(`s_${state.level}`);
    }
  }

  function meter(item) {
    const { level, used, pace, percent } = item.state, live = !["gone", "stale", "passed"].includes(level);
    const bar = el("div", { class: "cpa-l-meter", role: "meter", "aria-valuemin": "0", "aria-valuemax": "100", "aria-valuenow": round(used, 1), "aria-label": t("meter", item.name, percentText(used)) });
    const part = (cls, from, to) => {
      const node = el("i", { class: cls });
      node.style.left = `${from}%`;
      node.style.width = `${to - from}%`;
      return node;
    };
    const track = el("div", { class: "cpa-l-track" });
    if (live && percent > used) track.append(part("cpa-l-ghost", used, Math.min(100, percent)));
    track.append(part("cpa-l-fill", 0, used));
    bar.append(track);
    if (live && pace != null) {
      const mark = el("span", { class: "cpa-l-pace" }), label = el("small", { text: `${t("evenPace")} ${percentText(Math.round(pace))}` });
      mark.style.left = `${pace}%`;
      // The label slides along the marker so that it never leaves the bar.
      label.style.left = `${pace}%`;
      label.style.transform = `translateX(-${pace}%)`;
      bar.append(mark, label);
    }
    return bar;
  }

  function renderCards() {
    const fresh = !ui.cards.childElementCount;
    ui.cards.replaceChildren(...data.items.map((item) => {
      const { state } = item, { level, used, left, room, rate } = state, slow = left > 36 * HOUR;
      const stat = (name, value) => el("div", {}, el("small", { text: name }), el("span", { text: value }));
      const counts = left != null && left > 0 && level !== "gone";
      return paint(el("article", { class: `cpa-l-card${fresh ? " is-fresh" : ""}`, "data-level": level },
        el("header", {}, el("i", { class: "cpa-l-swatch" }), el("div", {}, el("h2", { text: item.label }), el("small", { text: item.accountName })),
          el("span", { class: "cpa-l-chip" }, icon(level), t(`v_${level}`))),
        level !== "none" && el("div", { class: "cpa-l-figures" },
          el("div", {}, el("strong", { text: percentText(used) }), el("span", { text: t("used") })),
          counts && el("div", {}, el("span", {}, el("b", { text: span(left) }), ` ${t("toReset")}`), el("small", { text: when(state.reset) }))),
        level !== "none" && meter(item),
        el("p", { class: "cpa-l-say" }, el("span", { text: sentence(state) }), rate > 0 && el("small", { text: t("basis", basis(state.span)) })),
        rate != null && el("div", { class: "cpa-l-stats" }, stat(t("pace"), rateText(rate, slow)), stat(t("room"), rateText(room, slow)))), item.color);
    }));
  }

  const inView = (item) => item.samples.some((sample) => sample.at >= data.from);

  function renderChart() {
    const items = data.items.filter((item) => inView(item) || (item.state.reset > data.now && item.state.level !== "gone"));
    for (const item of items) item.parts = splitCycles(item.samples, item.cycles);
    ui.plot.hidden = view.table;
    ui.table.hidden = !view.table;
    ui.legend.hidden = view.table;
    if (view.table) renderTable();
    else drawChart(items, items.filter((item) => !hidden.has(item.key)));
  }

  function renderLegend(items, { ramp, marks, forecasts }) {
    const focus = ui.legend.contains(document.activeElement) && document.activeElement.dataset.id;
    const key = (cls, text) => el("span", { class: "cpa-l-key" }, el("i", { class: cls }), el("span", { text }));
    ui.legend.replaceChildren(...[...items.map((item) => paint(el("button", {
      type: "button", class: "cpa-u-key", "data-id": item.key, title: t("legendHint"), "aria-pressed": String(!hidden.has(item.key)), onclick: () => {
        if (!hidden.delete(item.key)) hidden.add(item.key);
        renderChart();
      },
    }, el("i", { class: `is-line${item.pattern ? ` is-p${item.pattern}` : ""}` }), el("span", { text: item.name })), item.color)),
    forecasts && key("is-forecast", t("estimate")), ramp && key("is-ramp", t("paceKey", ramp.lead.name)),
    marks.some((mark) => !mark.early) && key("is-reset", t("reset")), marks.some((mark) => mark.early) && key("is-early", t("earlyReset"))].filter(Boolean));
    if (focus) [...ui.legend.querySelectorAll("[data-id]")].find((node) => node.dataset.id === focus)?.focus();
  }

  function drawChart(items, visible) {
    const { from, first, step, now } = data, refocus = ui.plot.contains(document.activeElement);
    const width = Math.max(300, Math.round(ui.plot.clientWidth || 720)), narrow = width < 560, height = narrow ? 290 : 350;
    const left = 40, right = width - (narrow ? 12 : 20), top = 34, base = height - 42;
    const active = visible.filter((item) => item.state.level !== "gone");
    const lines = active.map((item) => item.state.line).filter(Boolean).sort((a, b) => a.start - b.start);
    const [begin, end] = chartDomain(from, now, first, lines[0]?.start ?? null, active.map((item) => item.state.reset).filter((reset) => reset != null));
    const x = linearScale(begin, end, left, right), y = linearScale(0, 100, base, top);
    const text = (xx, yy, content, anchor = "middle", cls) => {
      const node = svg("text", { x: fx(xx), y: fx(yy), "text-anchor": anchor, class: cls });
      node.textContent = content;
      return node;
    };
    const rule = (xx, cls, y1 = top) => svg("line", { x1: fx(xx), x2: fx(xx), y1: fx(y1), y2: base, class: cls });
    const dot = (xx, yy, color, cls = "cpa-u-dot", r = 4) => paint(svg("circle", { cx: fx(xx), cy: fx(yy), r, class: cls }), color);
    const chart = svg("svg", { width, height, viewBox: `0 0 ${width} ${height}`, class: "cpa-u-svg", tabindex: "0", role: "img", "aria-label": t("chartLabel") });
    const defs = svg("defs"), back = svg("g"), grid = svg("g", { class: "cpa-u-grid" }), marks = svg("g"), notes = svg("g"), dots = svg("g");
    const clip = svg("clipPath", { id: "cpa-l-clip" }), cover = svg("rect", { x: left - 8, y: 0, width: right - left + 16, height, class: reveal ? "cpa-l-reveal" : null });
    clip.append(cover);
    defs.append(clip);
    reveal = false;

    if (end > now) back.append(svg("rect", { x: fx(x(now)), y: top, width: fx(right - x(now)), height: base - top, class: "cpa-l-future" }));
    const ramp = paceRamps(active, x, begin, end);
    for (const { start, end: stop, from: low, to: high } of ramp?.ramps || []) {
      const [x0, x1] = [x(start), x(stop)], [y0, y1] = [y(low), y(high)];
      back.append(svg("path", { d: areaPath([x0, x1], [y0, y1], [base, base]), class: "cpa-l-ramp" }), svg("path", { d: linePath([x0, x1], [y0, y1]), class: "cpa-l-rampline" }));
    }

    for (const value of [0, 25, 50, 75, 100]) {
      const yy = fx(y(value));
      if (value) grid.append(svg("line", { x1: left, x2: right, y1: yy, y2: yy, class: value === 100 ? "cpa-l-limit" : null }));
      grid.append(text(left - 8, yy + 4, `${value}%`, "end"));
    }
    grid.append(svg("line", { x1: left, x2: right, y1: base, y2: base, class: "cpa-u-base" }));
    const { step: tickStep, ticks } = timeTicks(begin, end, right - left, offsetOf, narrow ? 54 : 68);
    for (const at of ticks) {
      const xx = x(at), midnight = (at + offsetOf(at)) % DAY === 0;
      const label = !midnight ? hm(at) : tickStep <= DAY && end - begin <= 16 * DAY ? `${weekday(at)} ${new Date(at * 1000).getDate()}` : md(at);
      grid.append(svg("line", { x1: fx(xx), x2: fx(xx), y1: base, y2: base + 4, class: "cpa-u-base" }), text(xx, base + 17, label, xx - left < 20 ? "start" : right - xx < 20 ? "end" : "middle"));
    }

    // Everything before the first reading is labelled, not left as an odd blank.
    if (first != null && first > begin) {
      const xx = x(first), roomy = xx - left > right - xx, tx = roomy ? xx - 12 : xx + 12, anchor = roomy ? "end" : "start";
      back.append(svg("rect", { x: left, y: top, width: fx(xx - left), height: base - top, class: "cpa-l-before" }), rule(xx, "cpa-l-start"));
      const few = Math.max(...visible.map((item) => item.samples.length), 0) < MIN_READINGS;
      if (few ? Math.max(xx - left, right - xx) > 190 : xx - left > 190) {
        // Opposite the readings, so the note never sits on them.
        const yy = y(Math.max(...visible.map((item) => item.latest.used), 0) < 50 ? 76 : 34);
        notes.append(text(tx, yy, t("started", dayTime(first)), anchor, "cpa-l-note"));
        if (few) {
          // Break the hint after its comma, since SVG text does not wrap.
          const hint = t("startedHint", every()), parts = narrow ? hint.split(/(?<=[,，])\s*/) : [hint];
          parts.forEach((part, i) => notes.append(text(tx, yy + 17 + i * 15, part, anchor, "cpa-l-soft")));
        }
      }
    }

    const events = resetMarks(active.concat(visible.filter((item) => item.state.level === "gone")), x, begin, now).filter((mark) => mark.at <= end);
    let lastLabel = -Infinity;
    events.forEach((mark, i) => {
      const xx = x(mark.at), next = i + 1 < events.length ? x(events[i + 1].at) : right + 20;
      if (mark.early) {
        back.append(rule(xx, "cpa-l-early"));
        notes.append(svg("path", { d: `M${fx(xx)},${top - 17}l6,6l-6,6l-6,-6Z`, class: "cpa-l-gem" }));
      } else {
        if (!mark.minor) back.append(rule(xx, "cpa-l-resetline"));
        notes.append(svg("circle", { cx: fx(xx), cy: top - 11, r: 3.5, class: "cpa-l-ring" }));
      }
      const label = mark.early ? t("earlyReset") : mark.next ? t("resets", when(mark.at)) : "";
      const size = label.length * 6.2 + 12, side = mark.next || right - xx < size ? "end" : "start";
      const edge = side === "end" ? xx - size : xx;
      if (label && edge > lastLabel && edge > left - 30 && (side === "end" || xx + size < next)) {
        notes.append(text(side === "end" ? xx - 10 : xx + 10, top - 7, label, side));
        lastLabel = side === "end" ? xx : xx + size;
      } else lastLabel = Math.max(lastLabel, xx + 6);
    });

    const beyond = Math.min(...active.map((item) => (item.state.reset > end ? item.state.reset : Infinity)));
    if (beyond < Infinity && lastLabel < right - 130) notes.append(text(right, top - 7, `${t("resets", when(beyond))} →`, "end"));

    const line = (xs, ys, cls, item) => marks.append(paint(svg("path", { d: linePath(xs, ys), class: item.pattern ? `${cls} is-p${item.pattern}` : cls }), item.color));
    const labels = [];
    let forecasts = false;
    visible.forEach((item, order) => {
      const runs = item.parts.flatMap((cycle) => splitGaps(cycle.samples.filter((sample) => sample.at >= begin), step));
      const wash = svg("linearGradient", { id: `cpa-l-wash-${order}`, x1: 0, y1: top, x2: 0, y2: base, gradientUnits: "userSpaceOnUse" });
      wash.append(paint(svg("stop", { offset: 0, class: "cpa-l-wash" }), item.color), paint(svg("stop", { offset: 1, class: "cpa-l-wash is-end" }), item.color));
      defs.append(wash);
      for (const run of runs) {
        const xs = run.map((sample) => x(sample.at)), ys = run.map((sample) => y(sample.used));
        if (run.length === 1) {
          marks.append(dot(xs[0], ys[0], item.color, "cpa-l-lone", 2));
          continue;
        }
        marks.append(svg("path", { d: areaPath(xs, ys, ys.map(() => base)), fill: `url(#cpa-l-wash-${order})` }));
        line(xs, ys, "cpa-u-line", item);
      }
      const { state } = item, last = item.latest;
      if (state.level === "gone" || last.at < begin) return;
      const x0 = x(last.at), y0 = y(last.used);
      if (state.ready && state.reset != null) {
        forecasts = true;
        const stop = Math.min(state.hitAt ?? state.reset, end), high = last.used + state.rate * (stop - last.at);
        line([x0, x(stop)], [y0, y(high)], "cpa-u-line cpa-l-forecast", item);
        if (state.hitAt != null && state.hitAt <= end) {
          const x1 = x(state.hitAt), x2 = x(Math.min(state.reset, end));
          marks.append(svg("path", { d: `M${fx(x1)},${top}H${fx(x2)}`, class: "cpa-l-dry" }), svg("path", { d: `M${fx(x1 - 4)},${top - 4}l8,8m0,-8l-8,8`, class: "cpa-l-hit" }));
          const hit = `≈ ${about(state.hitAt)}`, gone = t("without", earlyBy(state)), roomy = right - x1 > Math.max(hit.length, gone.length) * 7;
          labels.push({ x: roomy ? x1 + 8 : x1 - 9, y: top + 18, text: hit, anchor: roomy ? "start" : "end", strong: true });
          if (roomy && x2 - x1 > gone.length * 6.2) labels.push({ x: x1 + 8, y: top + 33, text: gone, anchor: "start" });
        } else if (state.reset <= end) {
          if (x(stop) - x0 > 14) marks.append(dot(x(stop), y(high), item.color, "cpa-l-end"));
          if (x(stop) - x0 > 48) labels.push({ x: x(stop) - 8, y: y(high) - 9, text: `≈${percentText(Math.round(state.percent))}`, anchor: "end" });
        }
      }
      if (state.level !== "stale") dots.append(dot(x0, y0, item.color, "cpa-l-ping", 4));
      dots.append(dot(x0, y0, item.color, "cpa-u-dot", 5));
      labels.push({ x: x0 - (x0 - left > 50 ? 9 : -9), y: last.used > 92 ? y0 + 20 : y0 - 10, text: percentText(last.used), anchor: x0 - left > 50 ? "end" : "start", strong: true });
    });
    // A label that would touch an earlier one is dropped; the cards show the same number.
    const placed = [];
    for (const label of labels.sort((a, b) => !!b.strong - !!a.strong)) {
      const size = label.text.length * 7, low = label.anchor === "end" ? label.x - size : label.anchor === "middle" ? label.x - size / 2 : label.x;
      if (placed.some((other) => Math.abs(other.y - label.y) < 13 && low < other.high && low + size > other.low)) continue;
      placed.push({ y: label.y, low, high: low + size });
      notes.append(text(label.x, label.y, label.text, label.anchor, label.strong ? "cpa-l-value" : "cpa-l-soft"));
    }
    if (end > now) {
      back.append(rule(x(now), "cpa-l-now"));
      grid.append(text(clamp(x(now), left + 14, right - 14), base + 33, t("now"), "middle", "cpa-u-axis-title"));
    }
    marks.setAttribute("clip-path", "url(#cpa-l-clip)");
    renderLegend(items, { ramp, marks: events, forecasts });

    const cross = svg("line", { y1: top, y2: base, class: "cpa-u-cross", display: "none" }), hover = svg("g");
    chart.append(defs, back, grid, marks, dots, notes, cross, hover);
    ui.plot.replaceChildren(chart);
    const tip = tipper(ui.plot);
    if (!visible.some((item) => item.samples.some((sample) => sample.at >= begin))) {
      ui.plot.append(el("p", { class: "cpa-l-over", text: t("noRange") }));
      return;
    }

    const at = (item, stop) => item.lookup.get(Math.floor(stop / step));
    for (const item of visible) item.lookup = new Map(item.samples.map((sample) => [Math.floor(sample.at / step), sample]));
    const firstStop = floorTo(Math.max(begin, Math.min(...visible.flatMap((item) => item.samples.filter((sample) => sample.at >= begin).slice(0, 1).map((sample) => sample.at)))), step);
    const lastStop = floorTo(forecasts ? end : now, step);
    const show = (time) => {
      const stop = clamp(floorTo(time + step / 2, step), firstStop, lastStop), future = stop > now, xx = x(clamp(stop, begin, end));
      hoverAt = stop;
      cross.setAttribute("x1", fx(xx));
      cross.setAttribute("x2", fx(xx));
      cross.setAttribute("display", "inline");
      hover.replaceChildren();
      const row = (item, value, name) => paint(el("div", { class: "cpa-u-tiprow" }, el("i", { class: item.pattern ? `is-p${item.pattern}` : null }), el("strong", { text: value }), el("span", { text: name })), item.color);
      const rows = visible.flatMap((item) => {
        const { state } = item;
        if (future) {
          if (!state.ready || stop > state.reset) return [];
          const value = Math.min(100, state.used + state.rate * (stop - state.at));
          hover.append(dot(xx, y(value), item.color));
          return [row(item, `≈${percentText(Math.round(value))}`, t("estimated", item.name))];
        }
        const sample = at(item, stop);
        if (sample) hover.append(dot(xx, y(sample.used), item.color));
        return [row(item, sample ? percentText(sample.used) : "—", sample ? item.name : `${item.name}, ${t("notRecorded")}`)];
      });
      const near = events.filter((mark) => Math.abs(x(mark.at) - xx) < 6).flatMap((mark) => mark.events.map((event) => el("div", { class: `cpa-l-event${event.early ? " is-early" : ""}`,
        text: event.early ? t("earlyEvent", event.item.name, percentText(event.from), percentText(event.to)) : t("resetEvent", event.item.name) })));
      tip.show(xx, top + 6, el("div", { class: "cpa-u-tiptime", text: `${weekday(stop)}, ${dayTime(stop)}` }), ...rows, ...near);
    };
    const hide = () => {
      cross.setAttribute("display", "none");
      hover.replaceChildren();
      hoverAt = null;
      tip.hide();
    };
    const pointed = (event) => {
      const box = chart.getBoundingClientRect();
      show(begin + ((((event.clientX - box.left) * width) / box.width - left) / (right - left)) * (end - begin));
    };
    chart.addEventListener("pointermove", pointed);
    chart.addEventListener("pointerdown", pointed);
    chart.addEventListener("pointerleave", hide);
    chart.addEventListener("blur", hide);
    chart.addEventListener("focus", () => show(hoverAt ?? now));
    chart.addEventListener("keydown", (event) => {
      // Dense ranges have several readings per pixel; one key press moves about four pixels.
      const stride = Math.max(step, floorTo((4 / (right - left)) * (end - begin), step));
      const next = { ArrowLeft: (hoverAt ?? now) - stride, ArrowRight: (hoverAt ?? now) + stride, Home: firstStop, End: lastStop }[event.key];
      if (event.key === "Escape") hide();
      if (next === undefined) return;
      event.preventDefault();
      show(next);
    });
    if (refocus) chart.focus();
  }

  function renderTable() {
    const { step, from } = data, cap = 1000, items = data.items.filter(inView);
    const maps = items.map((item) => new Map(item.samples.map((sample) => [floorTo(sample.at, step), sample])));
    const times = [...new Set(maps.flatMap((map) => [...map.keys()]))].filter((at) => at >= from).sort((a, b) => b - a);
    const head = [kit.t("time"), ...items.map((item) => item.name)];
    ui.table.replaceChildren(times.length ? el("table", { class: "cpa-u-table" },
      el("thead", {}, el("tr", {}, head.map((name) => el("th", { scope: "col", text: name })))),
      el("tbody", {}, times.slice(0, cap).map((at) => el("tr", {}, el("th", { scope: "row", text: `${weekday(at)}, ${dayTime(at)}` }),
        maps.map((map) => el("td", { text: percentText(map.get(at)?.used) })))))) : el("p", { class: "cpa-u-empty", text: t("noRange") }),
    ...(times.length > cap ? [muted(t("tableCap", cap, times.length))] : []));
  }

  function exportCSV() {
    if (!data) return;
    kit.saveCSV(page, `cpa-limits-${view.range}-${new Date(data.at).toISOString().slice(0, 16).replace(/[-:T]/g, "")}.csv`, csvRows(data.items, data.from));
  }

  function renderCycles() {
    const choices = data.items.filter((item) => item.cycles.length), item = choices.find((entry) => entry.key === view.cyclesOf) || choices[0];
    if (!item) return ui.cycles.replaceChildren(muted(t("noCycles")));
    const rows = cycleBounds(item, data.interval), shown = allCycles ? rows : rows.slice(0, 6), nodes = [];
    if (choices.length > 1) {
      const picker = segment(t("cycles"), choices.map((entry) => [entry.key, entry.name]), (cyclesOf) => {
        view.cyclesOf = cyclesOf;
        saveView();
        renderCycles();
      });
      syncSegment(picker, item.key);
      nodes.push(picker);
    }
    const finished = rows.filter((row) => row.ended && !row.cutShort && !row.earlyStop);
    if (finished.length > 1) nodes.push(el("p", { text: t("average", percentText(Math.round(finished.reduce((sum, row) => sum + 100 - row.peak, 0) / finished.length)), finished.length) }));
    else nodes.push(muted(rows.some((row) => row.ended) || item.state.left == null || item.state.left <= 0 ? t("cyclesHint") : t("firstCycle", when(item.state.reset))));
    const short = (item.period || WEEK) < 2 * DAY;
    nodes.push(el("ol", { class: "cpa-l-cycles" }, shown.map((row) => {
      const { priced, rows: models } = modelShares(row.usage);
      const fill = el("i", { class: "cpa-l-fill" });
      fill.style.width = `${clamp(row.peak, 0, 100)}%`;
      const dates = short ? `${dayTime(row.start)} – ${row.end == null ? t("running") : hm(row.end)}` : `${md(row.start)} – ${row.end == null ? t("running") : md(row.end)}`;
      const notes = [row.cutShort && t("endedEarly"), row.lateStart && t("recordedFrom", dayTime(row.from))].filter(Boolean).join(" · ");
      return paint(el("li", {},
        el("div", { class: "cpa-l-cyclehead" }, el("span", { text: dates }), row.early && el("em", {}, el("i", { class: "cpa-l-gemicon" }), t("earlyReset")),
          el("strong", { text: `${row.earlyStop ? "≥ " : ""}${t("peakUsed", percentText(row.peak))}` }),
          el("span", { class: "cpa-u-muted", text: row.end == null ? t("soFar") : t(row.earlyStop ? "unusedMost" : "unused", percentText(round(100 - row.peak, 1))) })),
        el("div", { class: "cpa-l-track" }, fill),
        models.length ? el("div", { class: "cpa-l-models", title: t(priced ? "byCost" : "byTokens") }, models.map((model, i) => el("span", {}, el("i", { "data-rank": model.model == null ? 3 : Math.min(i, 3) }),
          el("span", { text: model.model == null ? t("otherModels") : model.model || kit.t("empty") }), el("b", { text: shareText(model.share) })))) : row.usage && row.to > row.from && muted(t("noTraffic")),
        notes && muted(notes)), item.color);
    })));
    const usage = shown.map((row) => modelShares(row.usage)).filter((share) => share.rows.length);
    const foot = [usage.length && t(usage.every((share) => share.priced) ? "byCost" : "byTokens")].filter(Boolean);
    nodes.push(el("div", { class: "cpa-u-legend" }, foot.map(muted), rows.length > 6 && button(allCycles ? t("showLess") : t("showAll", rows.length), () => {
      allCycles = !allCycles;
      renderCycles();
    }, "cpa-u-link")));
    ui.cycles.replaceChildren(...nodes);
  }

  function renderValue() {
    const known = data.items.filter((item) => item.cycles.length).map((item) => [item, onePercent(item.cycles)]);
    ui.pair.classList.toggle("is-many", known.length > 3);
    ui.value.replaceChildren(...known.map(([item, value]) => {
      const head = el("div", { class: "cpa-l-valuehead" }, el("i", { class: "cpa-l-swatch" }), el("span", { text: item.name }), value && el("small", { text: value.rows.length === 1 ? t("fromCycle") : t("fromCycles", value.rows.length) }));
      if (!value) return paint(el("div", { class: "cpa-l-value1" }, head, muted(t("noValue", MIN_DELTA))), item.color);
      const priced = value.cost != null;
      const node = paint(el("div", { class: "cpa-l-value1" }, head,
        el("div", { class: "cpa-l-figures" }, priced && el("div", {}, el("strong", { text: `≈ ${usd(value.cost)}` }), el("span", { text: t("apiValue") })),
          el("div", {}, el(priced ? "b" : "strong", { text: `≈ ${compact(value.tokens)}` }), el("span", { text: ` ${t("tokens")}` }))),
        el("p", { text: priced ? t("fullValue", usd(rough(value.cost * 100)).replace(/\.00$/, "")) : t("fullTokens", compact(rough(value.tokens * 100))) }),
        value.rows.length > 1 && valueBars(value.rows, priced), value.unpriced.length > 0 && muted(t("unpriced", value.unpriced.join(", ")))), item.color);
      return node;
    }), muted(t("valueHint")));
  }

  function valueBars(rows, priced) {
    const shown = rows.filter((row) => !priced || row.cost != null), width = 260, height = 52, band = Math.min(30, width / shown.length), values = shown.map((row) => (priced ? row.cost : row.tokens));
    const y = linearScale(0, Math.max(...values), height - 1, 4), tipText = (row) => (priced ? t("valueTip", usd(row.cost)) : t("tokensTip", compact(row.tokens)));
    const chart = svg("svg", { width, height, viewBox: `0 0 ${width} ${height}`, class: "cpa-u-svg", role: "img",
      "aria-label": `${t("perCycle")}: ${shown.map((row) => `${md(row.from)} ${tipText(row)}`).join("; ")}` });
    const host = el("div", { class: "cpa-l-bars" }), tip = tipper(host);
    chart.append(svg("line", { x1: 0, x2: fx(band * shown.length), y1: height - 0.5, y2: height - 0.5, class: "cpa-l-barbase" }));
    shown.forEach((row, i) => {
      const hit = svg("g", { class: "cpa-l-bar" });
      hit.append(svg("rect", { x: fx(i * band), y: 0, width: fx(band), height, fill: "transparent" }), svg("path", { d: barPath(i * band + 1, Math.min(24, band - 2), height - 1, y(values[i])) }));
      hit.addEventListener("pointerenter", () => tip.show(i * band + band / 2, -4, el("div", { class: "cpa-u-tiptime", text: `${md(row.from)} – ${md(row.to)}` }), el("strong", { text: tipText(row) })));
      hit.addEventListener("pointerleave", tip.hide);
      chart.append(hit);
    });
    host.prepend(muted(t("perCycle")), chart);
    return host;
  }

  function renderHeat() {
    if (!data.series) return ui.heat.replaceChildren(muted(t("heatFailed")));
    const { buckets, series } = data.series, providers = new Set(data.items.map((item) => item.provider));
    const matched = series.filter((entry) => providers.has(entry.key.provider)), used = matched.length ? matched : series;
    const heat = heatBuckets(buckets, buckets.map((_, i) => used.reduce((sum, entry) => sum + entry.points[i].tokens.total, 0)));
    if (!heat.peak) return ui.heat.replaceChildren(muted(t("heatEmpty")));
    const dayName = (day) => fmt("l-dayname", { weekday: "short", timeZone: "UTC" }).format(Date.UTC(2024, 0, 1 + day));
    const hour = (value) => `${String(value % 24).padStart(2, "0")}:00`, slot = (day, at) => `${dayName(day)} ${hour(at)}–${hour(at + 1)}`;
    const width = Math.max(280, Math.round(ui.heat.clientWidth || 720)), left = 38, cell = (width - left) / 24, tall = clamp(cell * 0.62, 20, 26), top = 4, height = top + tall * 7 + 20;
    const chart = svg("svg", { width, height, viewBox: `0 0 ${width} ${height}`, class: "cpa-u-svg", tabindex: "0", role: "img", "aria-label": `${t("heatLabel")} ${t("busiest", slot(...heat.peak), compact(heat.max))}` });
    const host = el("div", { class: "cpa-l-heat" }, chart), tip = tipper(host), [today, thisHour] = localSlot(Date.now());
    const ring = svg("rect", { width: fx(cell - 2), height: tall - 2, rx: 3, class: "cpa-l-heatring", display: "none" });
    const place = (day, at) => [fx(left + at * cell + 1), fx(top + day * tall + 1)];
    heat.cells.forEach((row, day) => {
      const name = svg("text", { x: left - 8, y: fx(top + (day + 0.5) * tall + 4), "text-anchor": "end" });
      name.textContent = dayName(day);
      chart.append(name);
      row.forEach((entry, at) => {
        const [x, y] = place(day, at);
        chart.append(svg("rect", { x, y, width: fx(cell - 2), height: tall - 2, rx: 3, class: "cpa-l-heatcell", "data-heat": heatLevel(entry.mean, heat.max) }));
      });
    });
    for (let at = 0; at < 24; at += cell < 24 ? 6 : 3) {
      const node = svg("text", { x: fx(left + at * cell + 1), y: height - 5, "text-anchor": "start" });
      node.textContent = hour(at);
      chart.append(node);
    }
    const [nx, ny] = place(today, thisHour);
    chart.append(svg("rect", { x: nx, y: ny, width: fx(cell - 2), height: tall - 2, rx: 3, class: "cpa-l-heatnow" }), ring);
    let spot = null;
    const show = (day, at) => {
      spot = [day, at];
      const [x, y] = place(day, at), entry = heat.cells[day][at];
      ring.setAttribute("x", x);
      ring.setAttribute("y", y);
      ring.setAttribute("display", "inline");
      tip.show(x + cell / 2, Math.max(0, y - 14), el("div", { class: "cpa-u-tiptime", text: slot(day, at) }), el("strong", { text: t("tokensTip", compact(entry.mean)) }), el("div", { class: "cpa-u-muted", text: t("heatShare", shareText(entry.sum / heat.total)) }));
    };
    const hide = () => {
      ring.setAttribute("display", "none");
      tip.hide();
    };
    const pointed = (event) => {
      const box = chart.getBoundingClientRect(), at = Math.floor((event.clientX - box.left - left) / cell), day = Math.floor((event.clientY - box.top - top) / tall);
      if (at >= 0 && at < 24 && day >= 0 && day < 7) show(day, at);
      else hide();
    };
    chart.addEventListener("pointermove", pointed);
    chart.addEventListener("pointerdown", pointed);
    chart.addEventListener("pointerleave", hide);
    chart.addEventListener("blur", hide);
    chart.addEventListener("focus", () => show(...(spot || heat.peak)));
    chart.addEventListener("keydown", (event) => {
      const [dy, dx] = { ArrowLeft: [0, -1], ArrowRight: [0, 1], ArrowUp: [-1, 0], ArrowDown: [1, 0] }[event.key] || [];
      if (event.key === "Escape") hide();
      if (dy === undefined) return;
      event.preventDefault();
      const [day, at] = spot || heat.peak;
      show(clamp(day + dy, 0, 6), clamp(at + dx, 0, 23));
    });
    const scale = el("div", { class: "cpa-l-scale", "aria-hidden": "true" }, el("span", { text: t("less") }), Array.from({ length: HEAT_LEVELS + 1 }, (_, i) => el("i", { "data-heat": i })), el("span", { text: `${t("more")} (${compact(heat.max)})` }));
    ui.heat.replaceChildren(el("p", { text: t("busiest", slot(...heat.peak), compact(heat.max)) }), host,
      el("div", { class: "cpa-l-heatfoot" }, muted(t("heatHint", md(heat.since / 1000), matched.length ? [...new Set(matched.map((entry) => entry.key.provider))].join(", ") : t("allProviders"))), scale));
  }

  // Countdowns move every half minute. New readings only come every quarter, so
  // the data is fetched again after five minutes, and never under an open tooltip.
  function pulse() {
    if (!page || loading || document.visibilityState !== "visible") return;
    if (Date.now() - lastAttempt > 300e3 && hoverAt == null) return load(true);
    if (!data || isBlocked()) return;
    assessAll();
    renderVerdict();
    renderCards();
  }

  function mount(params) {
    const main = document.querySelector("main.main-content");
    if (!main) return unmount();
    const range = params["cpa-range"], reload = Object.hasOwn(RANGES, range) && range !== view.range;
    if (reload) Object.assign(view, { range });
    if (!page || page.parentElement !== main || page.dataset.lang !== root.lang) {
      unmount();
      reveal = true;
      main.append((page = buildPage()));
      render();
    }
    root.dataset.cpaPage = "limits";
    timer ||= setInterval(pulse, 30e3);
    if (reload) saveView();
    mirrorHash();
    if (reload || (!loading && Date.now() - lastAttempt > 60e3)) load();
  }

  function unmount() {
    resizer?.disconnect();
    clearInterval(timer);
    timer = 0;
    page?.remove();
    page = ui = null;
    delete root.dataset.cpaPage;
  }

  kit.register({
    id: "limits", icon: "M4 17a8.5 8.5 0 1 1 16 0M12 15l4-5", label: () => t("nav"), mount, unmount,
    retry: () => page && error && error.kind !== "disabled" && load(),
  });
})();
