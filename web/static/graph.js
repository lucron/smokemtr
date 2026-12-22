// Latency graphs: every <div class="g" data-target data-range data-h> becomes
// a canvas with SmokePing's smoke and loss-coloured median, drawn from
// /api/series. Traced graphs (data-trace) get a ribbon coloured by AS path
// and change markers from /api/routes, and hover shows a step's trace from
// /api/trace. The 10d and 360d graphs draw hourly and daily buckets: the
// ribbon stacks a bucket's AS path mix, the trace is the dominant path's. Click pins a step; on a target page the URL then links
// to it (?pin=<range>,<unix time>), ←/→ step, Esc releases.
// HTTP targets have their phases as stacked areas under the smoke.
// Multi-host graphs (data-multi, naming the metric) draw one median line per target from
// /api/multi and a table of the lines instead of the legend.
'use strict';
(function () {
  // SmokePing's loss colours for 0, 1, 2, 3, 4–9, 10–18, 19–20 of 20 pings;
  // style.css has the same list for the key.
  const LOSSC = ['#26ff00', '#00b8ff', '#0059ff', '#5e00ff', '#7e00ff', '#dd00ff', '#ff0000'];
  // Route colours by AS path letter (A, B, …); later ones are grey. style.css
  // has the same list for the swatches.
  const ROUTEC = ['#4c78a8', '#f58518', '#54a24b', '#b279a2', '#9d755d', '#72b7b2'];
  const rcol = i => ROUTEC[i] || '#9a9a9a';
  const letter = i => i < 26 ? String.fromCharCode(65 + i) : String(i + 1);
  const aspath = p => p.length ? p.map(a => 'AS' + a).join(' › ') : 'no AS known';
  const DAY = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
  const MON = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

  const pad = n => String(n).padStart(2, '0');
  const fms = v => !isFinite(v) ? '—' : v < 100 ? v.toFixed(1) : String(Math.round(v));
  const css = v => getComputedStyle(document.documentElement).getPropertyValue(v).trim();
  // Loss as a colour index, scaled to 20 pings like the key.
  const lossIdx = (loss, n) => {
    const l = Math.round(loss * 20 / n);
    return l <= 0 ? 0 : l <= 3 ? l : l <= 9 ? 4 : l <= 18 ? 5 : 6;
  };
  const el = (tag, cls, text) => {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  };

  function ftime(t) {
    const d = new Date(t * 1000);
    return DAY[d.getDay()] + ' ' + d.getDate() + ' ' + MON[d.getMonth()] + ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes());
  }
  function hm(t) {
    const d = new Date(t * 1000);
    return pad(d.getHours()) + ':' + pad(d.getMinutes());
  }
  function nice(x) {
    const p = Math.pow(10, Math.floor(Math.log10(x))), f = x / p;
    return (f <= 1 ? 1 : f <= 2 ? 2 : f <= 2.5 ? 2.5 : f <= 5 ? 5 : 10) * p;
  }

  // Time axis labels: every 30 min for 3 h, every 3 h for 30 h with the day
  // name at midnight, days for 10 d, months for 360 d. Local time of the
  // browser.
  function ticks(t0, t1, rid) {
    const out = [], d = new Date(t0 * 1000), s = () => d.getTime() / 1000;
    if (rid === '360d') {
      d.setDate(1); d.setHours(0, 0, 0, 0);
      for (; s() < t1; d.setMonth(d.getMonth() + 1)) if (s() >= t0) out.push([s(), d.getMonth() ? MON[d.getMonth()] : String(d.getFullYear())]);
      return out;
    }
    if (rid === '10d') {
      d.setHours(0, 0, 0, 0);
      for (; s() < t1; d.setDate(d.getDate() + 1)) if (s() >= t0) out.push([s(), DAY[d.getDay()] + ' ' + d.getDate()]);
      return out;
    }
    const every = rid === '3h' ? 30 : 180;
    d.setMinutes(Math.floor(d.getMinutes() / 30) * 30, 0, 0);
    while (s() < t1) {
      const m = d.getHours() * 60 + d.getMinutes();
      if (s() >= t0 && m % every === 0) out.push([s(), m === 0 && rid !== '3h' ? DAY[d.getDay()] : pad(d.getHours()) + ':' + pad(d.getMinutes())]);
      d.setTime(d.getTime() + 1800000);
    }
    return out;
  }

  // decode turns the API's points into {t, s (sorted ms), loss, n, med, lf
  // (lost fraction)}, buckets also {mix}; missing steps have none set.
  function decode(j, rid) {
    const pts = j.points.map((p, i) => {
      const t = j.start + i * j.step;
      if (!p) return {t, none: true, s: [], loss: 0, n: 0, med: NaN};
      const s = [];
      let a = 0;
      for (let k = 1; k < p.length; k++) { a += p[k]; s.push(a / 1000); }
      const d = {t, s, loss: p[0], n: p[0] + s.length, med: s.length ? s[s.length >> 1] : NaN};
      if (j.medians) d.med = j.medians[i] === null ? NaN : j.medians[i] / 1000;
      d.lf = j.lost ? j.lost[i][0] / j.lost[i][1] : d.loss / d.n;
      if (j.mix) d.mix = j.mix[i];
      if (j.phases) { d.ph = j.phases[i] && j.phases[i].map(v => v / 1000); d.ans = j.answers && j.answers[i]; }
      return d;
    });
    const got = pts.filter(d => d.s.length);
    const hi = got.map(d => d.s[Math.floor(d.s.length * .85)]).sort((a, b) => a - b);
    const mmax = Math.max(0, ...pts.filter(d => isFinite(d.med)).map(d => d.med));
    let ymax = Math.max(hi.length ? hi[Math.floor(hi.length * .97)] * 1.15 : 10, mmax * 1.1, 1);
    const st = nice(ymax / 4);
    ymax = Math.ceil(ymax / st) * st;
    const yt = [];
    for (let v = st; v <= ymax + 1e-9; v += st) yt.push(v);
    const t0 = j.start, t1 = j.start + pts.length * j.step;
    return {S: j.step, t0, t1, pts, ymax, yt, xt: ticks(t0, t1, rid), bucket: !!j.lost, http: !!j.phases, aspaths: j.aspaths || []};
  }

  // decodeMulti turns an /api/multi answer into the shape of decode: pts is
  // the grid of the smallest step, lines the targets with v (medians in ms,
  // NaN for none) on their own grid. The y axis starts at 0 only if the lines
  // do not all run far above it, so that targets a few ms apart separate; rare
  // spikes are cut at the top, the tooltip has their value.
  function decodeMulti(j, rid) {
    const lines = j.series.map(s => ({...s, v: s.medians.map(m => m === null ? NaN : m / 1000)}));
    const S = Math.min(...lines.map(l => l.step)), t0 = Math.min(...lines.map(l => l.start)),
      t1 = Math.max(...lines.map(l => l.start + l.v.length * l.step)), pts = [];
    for (let t = t0; t < t1; t += S) pts.push({t});
    const all = lines.flatMap(l => l.v.filter(isFinite)).sort((a, b) => a - b), q = f => all[Math.floor((all.length - 1) * f)];
    let lo = 0, hi = 10;
    if (all.length) {
      hi = Math.max(Math.min(q(1), q(.99) * 1.4), .1);
      lo = q(0) > hi / 2 ? q(0) : 0;
      const m = (hi - lo) * .08;
      hi += m;
      if (lo) lo -= m;
    }
    const st = nice((hi - lo) / 4), ymin = Math.floor(lo / st) * st, ymax = Math.ceil(hi / st) * st, yt = [];
    for (let v = ymin || st; v <= ymax + st / 1e6; v += st) yt.push(v);
    return {S, t0, t1, pts, ymin, ymax, yt, xt: ticks(t0, t1, rid), bucket: S >= 3600, lines, digits: st < .1 ? 2 : 1};
  }
  // lineAt is the index of time t on a line's own grid.
  const lineAt = (l, t) => Math.floor((t - l.start) / l.step);
  const DASH = [[], [6, 4], [2, 3]], DASHCSS = ['solid', 'dashed', 'dotted'];
  // Colours beyond the eighth are grey: more hues could not be told apart.
  const scol = i => css(i < 8 ? '--s' + i : '--muted');
  function swatch(l) {
    const e = el('span', 'ln ' + (l.color < 8 ? 's' + l.color : ''));
    e.style.borderTopStyle = DASHCSS[Math.min(l.dash, 2)];
    return e;
  }

  function drawLines(g, c, y, L, T, PW, PH) {
    const {lines, t0, t1} = g.ser, x = t => L + (t - t0) / (t1 - t0) * PW;
    c.save();
    c.beginPath(); c.rect(L, T, PW, PH); c.clip();
    c.lineJoin = 'round';
    lines.forEach((l, k) => {
      c.strokeStyle = c.fillStyle = scol(l.color);
      c.globalAlpha = g.hi === undefined || g.hi === k ? 1 : .15;
      c.lineWidth = g.hi === k ? 2.5 : 1.6;
      c.setLineDash(DASH[Math.min(l.dash, 2)]);
      c.beginPath();
      l.v.forEach((v, i) => {
        if (!isFinite(v)) return;
        const px = x(l.start + (i + .5) * l.step), py = y(v);
        if (i && isFinite(l.v[i - 1])) c.lineTo(px, py);
        else {
          c.moveTo(px, py);
          if (!isFinite(l.v[i + 1])) c.fillRect(px - 1, py - 1, 2, 2); // alone between gaps
        }
      });
      c.stroke();
      // A full loss is no gap in the data: a red mark at the bottom.
      c.setLineDash([]);
      c.fillStyle = '#ff0000';
      l.loss.forEach((p, i) => { if (p === 100) c.fillRect(x(l.start + i * l.step), T + PH - 5, Math.max(l.step / (t1 - t0) * PW, 1.5), 5); });
    });
    c.restore();
  }

  // multiTable lists the lines: at time t if given (tooltip), else their
  // statistics over the range (below the graph, where a row highlights its line).
  function multiTable(g, t) {
    const {lines, digits} = g.ser, ms = v => isFinite(v) ? v < 100 ? v.toFixed(digits) : String(Math.round(v)) : '—';
    const pct = v => (v && v < 1 ? v.toFixed(2) : v.toFixed(v % 1 ? 1 : 0)) + '\u00a0%';
    const tab = el('table', 'ml'), head = el('tr'), ph = t === undefined && lines.some(l => l.phases);
    for (const h of t === undefined ? ['ms', 'now', 'avg', 'min', 'max', 'loss'] : ['', 'ms', 'loss']) head.append(el('th', '', h));
    if (ph) PHASES.forEach((p, k) => head.append(el('th', k ? '' : 'sep', 'avg ' + p)));
    tab.append(head);
    lines.forEach((l, k) => {
      const row = el('tr'), name = el('td');
      name.append(swatch(l), t === undefined ? el('a', '', l.menu) : l.menu);
      row.append(name);
      let cells;
      const more = [];
      if (t === undefined) {
        name.lastChild.href = targetURL(l.key);
        const v = l.v.filter(isFinite), p = l.loss.filter(x => x !== null), sum = a => a.reduce((x, y) => x + y, 0);
        let last = l.v.length - 1;
        while (last > 0 && l.loss[last] === null) last--; // the current step has no run yet
        if (ph) for (let k = 0; k < 4; k++) more.push(l.phases ? ms(l.phases[k] / 1000) : '');
        cells = [ms(l.v[last]), ms(v.length ? sum(v) / v.length : NaN), ms(Math.min(...v)), ms(Math.max(...v)), p.length ? pct(sum(p) / p.length) : '—'];
        row.addEventListener('mouseenter', () => { g.hi = k; draw(g); });
        row.addEventListener('mouseleave', () => { g.hi = undefined; draw(g); });
      } else {
        const i = lineAt(l, t), p = l.loss[i];
        cells = p === null || p === undefined ? ['—', ''] : [ms(l.v[i]), pct(p)];
      }
      for (const x of cells) row.append(el('td', '', x));
      more.forEach((x, k) => row.append(el('td', k ? '' : 'sep', x)));
      tab.append(row);
    });
    return tab;
  }

  // Phases of an HTTP request, in the order of the API.
  const PHASES = ['connect', 'TLS', 'first byte', 'body'];

  let PIN = null;
  const page = document.body ? document.body.dataset.page : '';

  function Graph(wrap) {
    const g = {wrap, key: wrap.dataset.target, rid: wrap.dataset.range, h: +wrap.dataset.h || 120, hover: -1, ser: null,
      traced: 'trace' in wrap.dataset, multi: wrap.dataset.multi, wait: 0};
    g.cv = el('canvas');
    g.tip = el('div', 'tip');
    g.tip.hidden = true;
    wrap.append(g.cv, g.tip);
    g.ctx = g.cv.getContext('2d');
    g.cv.style.height = g.h + 'px';
    const leg = wrap.nextElementSibling;
    g.leg = leg && leg.classList.contains('leg') ? leg : null;
    new ResizeObserver(() => { draw(g); if (g.hover >= 0) showTip(g); }).observe(wrap);
    g.cv.addEventListener('mousemove', e => {
      if (PIN || !g.ser) return;
      const i = idxAt(g, e);
      if (i !== g.hover) { g.hover = i; draw(g); showTip(g); }
    });
    g.cv.addEventListener('mouseleave', () => {
      if (PIN === g) return;
      clearTimeout(g.wait);
      g.hover = -1; draw(g); g.tip.hidden = true;
    });
    g.cv.addEventListener('click', e => {
      if (!g.ser) return;
      const i = idxAt(g, e);
      if (PIN) { const same = PIN === g && i === g.hover; unpin(); if (same) return; }
      if (i >= 0) pin(g, i);
    });
    load(g);
    return g;
  }

  function load(g) {
    fetch('/api/' + (g.multi ? 'multi' : 'series') + '?' + new URLSearchParams({target: g.key, range: g.rid, ...g.multi && {metric: g.multi}}))
      .then(r => r.json().then(j => { if (!r.ok) throw new Error(j.error || r.statusText); return j; }))
      .then(j => {
        if (g.multi && !j.series.length) throw new Error('this graph names no measured target');
        g.ser = (g.multi ? decodeMulti : decode)(j, g.rid);
        draw(g);
        if (g.leg) g.leg.replaceChildren(...g.multi ? [multiTable(g)] : legend(g.ser));
        graphs.forEach(pinFromURL);
      })
      .catch(err => { g.failed = true; graphs.forEach(pinFromURL); g.cv.hidden = true; g.wrap.append(el('div', 'err muted', 'No data: ' + err.message)); });
    if (g.traced) routes(g.key).then(r => { g.rt = r; draw(g); if (g.hover >= 0) showTip(g); }, () => {});
  }

  // Route histories (/api/routes), one request per target for all its graphs.
  const ROUTES = new Map();
  function routes(key) {
    if (!ROUTES.has(key)) ROUTES.set(key, fetch('/api/routes?' + new URLSearchParams({target: key}))
      .then(r => r.json().then(j => { if (!r.ok) throw new Error(j.error || r.statusText); return j; })));
    return ROUTES.get(key);
  }
  // routeAt is the AS path index shown at step t, or null.
  function routeAt(rt, t) {
    const i = (t - rt.start) / rt.step;
    return i >= 0 && i < rt.steps.length ? rt.steps[i] : null;
  }
  const changeAt = (rt, t) => rt.changes.find(c => c.ts === t);

  function idxAt(g, e) {
    const {L, PW} = g.geo, n = g.ser.pts.length, i = Math.floor((e.offsetX - L) / PW * n);
    return i >= 0 && i < n ? i : -1;
  }

  function draw(g) {
    const W = g.wrap.clientWidth;
    if (!W || !g.ser) return;
    const H = g.h, dpr = window.devicePixelRatio || 1, c = g.ctx;
    if (g.cv.width !== Math.round(W * dpr) || g.cv.height !== Math.round(H * dpr)) {
      g.cv.width = Math.round(W * dpr);
      g.cv.height = Math.round(H * dpr);
    }
    c.setTransform(dpr, 0, 0, dpr, 0, 0);
    c.clearRect(0, 0, W, H);
    const smoke = css('--smoke'), grid = css('--grid'), muted = css('--muted'), line = css('--line'), fg = css('--fg');
    const RIB = g.traced ? 7 : 0;
    const L = 46, T = 6, PW = W - L - 8, PH = H - T - 20 - RIB, {pts, ymin = 0, ymax, t0, t1} = g.ser, n = pts.length, bw = PW / n;
    g.geo = {L, PW, T, PH};
    const y = v => T + PH - (Math.min(v, ymax) - ymin) / (ymax - ymin) * PH;

    c.font = '11px system-ui,sans-serif';
    c.lineWidth = 1;
    c.strokeStyle = grid;
    c.fillStyle = muted;
    c.textAlign = 'right';
    c.textBaseline = 'middle';
    for (const v of g.ser.yt) {
      const yy = Math.round(y(v)) + .5;
      c.beginPath(); c.moveTo(L, yy); c.lineTo(L + PW, yy); c.stroke();
      c.fillText((g.multi && v < 100 ? v.toFixed(g.ser.digits) : fms(v)) + ' ms', L - 4, yy);
    }
    c.textAlign = 'center';
    c.textBaseline = 'top';
    let lastX = -1e9;
    for (const [t, lab] of g.ser.xt) {
      const xx = Math.round(L + (t - t0) / (t1 - t0) * PW) + .5, lw = c.measureText(lab).width;
      c.beginPath(); c.moveTo(xx, T); c.lineTo(xx, T + PH); c.stroke();
      if (xx - lw / 2 > L && xx + lw / 2 < L + PW && xx - lw / 2 > lastX + 8) { c.fillText(lab, xx, T + PH + RIB + 5); lastX = xx + lw / 2; }
    }
    if (g.multi) drawLines(g, c, y, L, T, PW, PH);
    // Phases, stacked from the baseline: connect, TLS, first byte, body.
    c.globalAlpha = .45;
    for (let k = 0; k < 4 && g.ser.http; k++) {
      c.fillStyle = scol(k);
      pts.forEach((d, i) => {
        if (!d.ph) return;
        // Whole pixels without a minimum width: overlaps would show as stripes.
        const b = d.ph.slice(0, k).reduce((x, y) => x + y, 0), x = Math.round(L + i * bw), a = y(b + d.ph[k]);
        c.fillRect(x, a, Math.round(L + (i + 1) * bw) - x, y(b) - a);
      });
    }
    c.globalAlpha = 1;
    // Smoke: each pair of samples from the outside in adds one layer, so the
    // densest band is the middle of the distribution. Full loss: a red column.
    for (let i = 0; i < n && !g.multi; i++) {
      const d = pts[i], s = d.s, m = s.length, x = L + i * bw, w = Math.max(bw, 1);
      if (d.none) continue;
      if (!isFinite(d.med)) { c.fillStyle = 'rgba(255,0,0,.14)'; c.fillRect(x, T, w, PH); continue; }
      c.fillStyle = 'rgba(' + smoke + ',.085)';
      for (let k = 0; k < m >> 1; k++) { const a = y(s[m - 1 - k]), b = y(s[k]); c.fillRect(x, a, w, Math.max(b - a, .6)); }
    }
    for (let i = 0; i < n && !g.multi; i++) {
      const d = pts[i];
      if (!isFinite(d.med)) continue;
      c.fillStyle = LOSSC[lossIdx(d.loss, d.n)];
      c.fillRect(L + i * bw, y(d.med) - 1, Math.max(bw, 1.5), 2);
    }
    c.strokeStyle = line;
    c.strokeRect(L + .5, T + .5, PW, PH);
    if (g.rt) ribbon(g, c, L, T + PH + 1, PW, RIB - 1, bw);
    if (g.hover >= 0) {
      const x = L + g.hover * bw;
      c.strokeStyle = fg;
      c.globalAlpha = .55;
      c.strokeRect(Math.round(x) + .5, T + .5, Math.max(Math.round(bw), 2), PH);
      c.globalAlpha = 1;
    }
  }

  // ribbon draws the AS path of every step under the plot, a dashed line at
  // an AS path change and a tick on the ribbon at an IP-only change.
  function ribbon(g, c, L, y, PW, h, bw) {
    const {pts, t0, t1} = g.ser, rt = g.rt;
    if (g.ser.bucket) {
      // A bucket's AS paths stacked by their share of its traces.
      const idx = mixIdx(g);
      pts.forEach((d, i) => {
        if (!d.mix) return;
        // Whole pixels: fractional edges leave seams between buckets.
        const x = Math.round(L + i * bw), w = Math.max(Math.round(L + (i + 1) * bw) - x, 1);
        let yy = y;
        for (let k = 1; k < d.mix.length; k += 2) {
          const hh = d.mix[k + 1] / d.mix[0] * h;
          c.fillStyle = rcol(idx[d.mix[k]]);
          c.fillRect(x, yy, w, hh);
          yy += hh;
        }
      });
      if (g.rid !== '10d') return;
    }
    // Runs of one route as one rectangle: per-step ones leave seams.
    for (let i = 0; !g.ser.bucket && i < pts.length;) {
      const r = routeAt(rt, pts[i].t);
      let j = i + 1;
      while (j < pts.length && routeAt(rt, pts[j].t) === r) j++;
      if (r !== null && r !== undefined) {
        c.fillStyle = rcol(r);
        c.fillRect(L + i * bw, y, Math.max((j - i) * bw, 1), h);
      }
      i = j;
    }
    for (const ch of rt.changes) {
      if (ch.ts < t0 || ch.ts >= t1) continue;
      const x = Math.round(L + (ch.ts - t0) / (t1 - t0) * PW) + .5;
      if (ch.kind === 'as') {
        c.strokeStyle = rcol(ch.to);
        c.lineWidth = 1.5;
        c.setLineDash([4, 3]);
        c.beginPath(); c.moveTo(x, g.geo.T); c.lineTo(x, y + h); c.stroke();
        c.setLineDash([]);
        c.lineWidth = 1;
      } else {
        c.fillStyle = css('--fg');
        c.fillRect(x - .5, y - 3, 1.5, h + 3);
      }
    }
  }

  // mixIdx maps the AS paths of a bucket graph to the letters of the route
  // key (/api/routes, 10 days); older AS paths get the letters after them.
  function mixIdx(g) {
    if (g.idx) return g.idx;
    const k = p => p.join(','), known = new Map(g.rt.aspaths.map((p, i) => [k(p), i]));
    let next = g.rt.aspaths.length;
    g.idx = g.ser.aspaths.map(p => known.has(k(p)) ? known.get(k(p)) : next++);
    return g.idx;
  }

  function showTip(g) {
    const d = g.ser && g.ser.pts[g.hover];
    if (!d) { g.tip.hidden = true; return; }
    const S = g.ser.S, day = S === 86400;
    // Days are UTC days, as the buckets.
    const head = el('div', 'th', day ? new Date(d.t * 1000).toUTCString().slice(0, 11) + ' (UTC day)' : ftime(d.t) + ' – ' + hm(d.t + S));
    const body = el('div');
    if (g.multi) body.append(multiTable(g, d.t));
    else if (d.none) body.append(el('span', 'muted', g.ser.bucket ? 'No data in this ' + (day ? 'day.' : 'hour.') : 'No data for this step.'));
    else {
      const loss = g.ser.bucket ? (d.lf * 100).toFixed(d.lf && d.lf < .01 ? 2 : 1) + ' %' : d.loss + '/' + d.n;
      body.append('median ', el('b', '', fms(d.med) + ' ms'), ' · loss ', el('b', '', loss));
      if (d.loss) { const sw = el('span', 'sw l' + lossIdx(d.loss, d.n)); body.append(' ', sw); }
      if (d.ph) {
        const line = el('div');
        d.ph.forEach((v, k) => line.append(k ? ' · ' : '', el('span', 'sw p' + k), PHASES[k] + ' ', el('b', '', fms(v))));
        line.append(' ms');
        body.append(line);
      }
      if (d.ans) body.append(el('div', 'muted', (d.ans[0] ? 'HTTP ' + d.ans[0] : 'no answer') + (d.ans[1] ? ' · TLS 1.' + (d.ans[1] - 0x301) : '')));
    }
    const hint = el('div', 'hint muted', PIN === g ? 'Pinned: ←/→ step · Esc or click to release · ' : 'Click to pin');
    if (PIN === g) {
      const a = el('a', '', 'link');
      a.href = pinHref(g, g.hover);
      a.title = 'Link to this point';
      hint.append(a);
    }
    const parts = [head, body];
    const r = g.rt && !g.ser.bucket && routeAt(g.rt, d.t);
    if (g.rt && g.ser.bucket && d.mix) {
      const idx = mixIdx(g), line = el('div');
      line.append('routes ');
      for (let k = 1; k < d.mix.length; k += 2) {
        const sw = el('span', 'sw', '');
        sw.style.background = rcol(idx[d.mix[k]]);
        line.append(sw, el('b', '', letter(idx[d.mix[k]])), ' ' + d.mix[k + 1] + ' ');
      }
      line.append(el('span', 'muted', 'of ' + d.mix[0] + ' traces'));
      if (d.mix.length === 3) line.append(' ', el('span', 'muted', aspath(g.ser.aspaths[d.mix[1]])));
      parts.push(line);
    }
    if (g.rt && r !== null && r !== undefined && r !== false) {
      const line = el('div');
      line.append('route ', el('span', 'sw', ''), el('b', '', letter(r)), ' ', el('span', 'muted', aspath(g.rt.aspaths[r])));
      line.children[0].style.background = rcol(r);
      const ch = changeAt(g.rt, d.t);
      if (ch) line.append(' · ', ch.kind === 'as' ? el('b', '', 'AS path changed') : el('span', '', 'new routers'));
      parts.push(line);
    }
    if (g.traced && !d.none && (!g.ser.bucket || d.mix)) {
      const box = el('div', 'trace');
      showTrace(g, d, box);
      parts.push(box);
    }
    g.tip.replaceChildren(...parts, hint);
    g.tip.hidden = false;
    // Narrow screens: in the flow below the graph, pushing the page down,
    // instead of over the next graph.
    const W = g.wrap.clientWidth;
    g.tip.style.position = W < 600 ? 'static' : '';
    if (W < 600) return;
    const {L, PW, T} = g.geo, x = L + (g.hover + .5) * PW / g.ser.pts.length, tw = g.tip.offsetWidth;
    let left = x + 14;
    if (left + tw > W) left = x - 14 - tw;
    if (left < 0) left = Math.max(0, W - tw);
    g.tip.style.left = left + 'px';
    g.tip.style.top = (T + 4) + 'px';
  }

  // Traces are fetched once per target and step and kept for the page:
  // target|ts → the /api/trace answer, or null for a step without a trace.
  const TRACES = new Map(), PENDING = new Map();

  // showTrace fills box with the trace of step d, from TRACES or, once the
  // pointer rests on the step, from the API, so that sweeping across a graph
  // sends no requests.
  function showTrace(g, d, box) {
    const k = g.key + '|' + d.t + (g.ser.bucket ? '|' + g.rid : '');
    clearTimeout(g.wait);
    if (TRACES.has(k)) { box.replaceChildren(...hopTable(TRACES.get(k), PIN === g, g.ser.S)); return; }
    box.append(el('span', 'muted', 'Loading trace…'));
    g.wait = setTimeout(() => {
      let p = PENDING.get(k);
      if (!p) {
        const q = {target: g.key, ts: d.t};
        if (g.ser.bucket) q.range = g.rid;
        p = fetch('/api/trace?' + new URLSearchParams(q))
          .then(r => r.status === 404 ? null : r.json().then(j => { if (!r.ok) throw new Error(j.error || r.statusText); return j; }))
          .then(j => { TRACES.set(k, j); return j; })
          .finally(() => PENDING.delete(k));
        PENDING.set(k, p);
      }
      const cur = () => g.ser.pts[g.hover] === d;
      p.then(() => { if (cur()) showTip(g); },
        err => { if (cur()) box.replaceChildren(el('span', 'muted', 'Trace: ' + err.message)); });
    }, PIN === g ? 0 : 150);
  }

  // hopTable shows a trace as mtr does: one row per hop by name and AS, the
  // address only without a name or when pinned. Hops that differ from the
  // previous trace are highlighted (a silent hop on either side is no
  // change); loss at a hop that the destination does not show is greyed as
  // probable ICMP rate limiting.
  function hopTable(tr, pinned, S) {
    if (!tr) return [el('span', 'muted', 'No trace for this step.')];
    const hops = tr.hops, n = hops.length, ph = tr.prev ? tr.prev.hops : null;
    const loss = h => h.sent ? (h.sent - h.recv) / h.sent : 1;
    const addrs = h => h.addrs.map(a => a.addr).sort();
    const same = (a, b) => a.length === b.length && a.every((x, i) => x === b[i]);
    const destLoss = n ? loss(hops[n - 1]) : 1;
    let changed = !!ph && ph.slice(n).some(a => a.length > 0);
    const tab = el('table', 'hops'), head = el('tr');
    for (const [c, t] of [['', '#'], ['l', 'Host'], ['l as', 'AS'], ['', 'Loss'], ['', 'Avg'], ['', 'Best'], ['', 'Wrst']]) head.append(el('th', c, t));
    tab.append(head);
    hops.forEach((h, i) => {
      const row = el('tr'), a = addrs(h), host = el('td', 'l'), as = el('td', 'l muted as');
      if (ph && a.length && (!ph[i] || (ph[i].length && !same(a, ph[i].slice().sort())))) { row.className = 'chg'; changed = true; }
      if (!a.length) host.append(el('span', 'muted', '???'));
      else {
        const x = h.addrs[0];
        host.append(x.name || x.addr);
        if (x.name && x.name !== x.addr && pinned) host.append(' ', el('span', 'mono muted', x.addr));
        if (h.addrs.length > 1) host.append(' ', el('span', 'muted', '+' + (h.addrs.length - 1)));
        host.title = a.join(', ');
        if (x.asn) as.textContent = 'AS' + x.asn;
      }
      const l = el('td', '', h.sent ? Math.round(loss(h) * 100) + '%' : '');
      if (i < n - 1 && a.length && tr.reached && loss(h) > destLoss) {
        l.className = 'rl';
        l.title = 'Loss only at this hop, not at the destination: likely ICMP rate limiting';
      }
      const ms = v => el('td', '', h.recv ? fms(v / 1000) : '');
      row.append(el('td', '', String(i + 1)), host, as, l, ms(h.avg), ms(h.best), ms(h.worst));
      tab.append(row);
    });
    const notes = [];
    if (tr.traces) notes.push('main route: hop stats of its ' + tr.traces + ' traces in this ' + (S === 86400 ? 'day' : 'hour'));
    if (!tr.reached) notes.push('destination did not answer');
    if (changed) notes.push('route differs from the trace at ' + (tr.ts - tr.prev.ts < 86400 ? hm(tr.prev.ts) : ftime(tr.prev.ts)));
    return notes.length ? [tab, el('div', 'muted', notes.join(' · '))] : [tab];
  }

  // legend: the medians' average, max, min, latest and standard deviation,
  // and the loss average, max and latest, as SmokePing prints them.
  function legend(ser) {
    const [med, lost] = ser.http ? ['median load time ', 'failed '] : ['median rtt ', 'packet loss '];
    const m = ser.pts.filter(d => isFinite(d.med)).map(d => d.med);
    const seen = ser.pts.filter(d => !d.none);
    if (!seen.length) return [el('span', '', 'No data in this range.')];
    const lastSeen = seen[seen.length - 1];
    const avg = m.length ? m.reduce((a, b) => a + b, 0) / m.length : NaN;
    const sd = m.length ? Math.sqrt(m.reduce((a, b) => a + (b - avg) ** 2, 0) / m.length) : NaN;
    const lp = seen.map(d => d.lf * 100);
    const lavg = lp.reduce((a, b) => a + b, 0) / lp.length;
    return [
      med, el('b', '', isFinite(avg) ? fms(avg) + '\u00a0ms' : '—'), '\u00a0avg · ' + fms(m.length ? Math.max(...m) : NaN) + '\u00a0max · ' +
        fms(m.length ? Math.min(...m) : NaN) + '\u00a0min · ' + fms(lastSeen.med) + '\u00a0now · ' + fms(sd) + '\u00a0sd',
      el('span', 'loss', lost),
    ].concat([el('b', '', lavg.toFixed(2) + '\u00a0%'), '\u00a0avg · ' + Math.max(...lp).toFixed(0) + '\u00a0%\u00a0max · ' + lp[lp.length - 1].toFixed(0) + '\u00a0%\u00a0now']);
  }

  // On a target page the URL follows the pinned point, so it can be shared.
  // pinHref links to a point on its target page: /target/<key>?pin=<range>,<t>.
  const metricArg = g => g.multi && g.multi !== 'total' ? 'metric=' + g.multi + '&' : '';
  const targetURL = key => '/target/' + key.split('/').map(encodeURIComponent).join('/');
  function pinHref(g, i) {
    return targetURL(g.key) + '?' + metricArg(g) + 'pin=' + g.rid + ',' + g.ser.pts[i].t;
  }
  function setPinURL(g, i) {
    if (page !== 'target') return;
    const q = metricArg(g) + (i >= 0 ? 'pin=' + g.rid + ',' + g.ser.pts[i].t : '');
    try { history.replaceState(null, '', location.pathname + (q && '?' + q.replace(/&$/, ''))); } catch (e) { /* ignore */ }
  }
  function pin(g, i) {
    PIN = g; g.hover = i; g.tip.classList.add('pin');
    draw(g); showTip(g); setPinURL(g, i);
  }
  function unpin() {
    const g = PIN;
    if (!g) return;
    PIN = null; g.tip.classList.remove('pin'); g.hover = -1; g.tip.hidden = true;
    draw(g); setPinURL(g, -1);
  }
  // pinFromURL pins the point of the URL's ?pin=<range>,<t>. A point that
  // has left its range (an old link) is pinned in the shortest longer range
  // that still holds it, on the bucket containing it. It runs whenever a
  // graph has loaded, since the choice depends on the graphs before it.
  const RANGES = ['3h', '30h', '10d', '360d'];
  function pinFromURL(g) {
    const p = new URLSearchParams(location.search).get('pin');
    if (page !== 'target' || !p || PIN || !g.ser) return;
    const [rid, ts] = p.split(','), t = +ts, want = RANGES.indexOf(rid), rank = x => RANGES.indexOf(x.rid);
    const holds = x => t >= x.ser.t0 && t < x.ser.t1;
    if (want < 0 || rank(g) < want || !isFinite(t) || !holds(g)) return;
    for (const o of graphs) {
      if (o === g || o.key !== g.key || rank(o) < want || rank(o) >= rank(g) || o.failed) continue;
      if (!o.ser || holds(o)) return; // o decides once loaded, or pins itself
    }
    const i = Math.floor((t - g.ser.t0) / g.ser.S);
    if (i >= 0 && i < g.ser.pts.length) requestAnimationFrame(() => { if (!PIN) { pin(g, i); g.wrap.scrollIntoView({block: 'center'}); } });
  }



  document.addEventListener('keydown', e => {
    if (!PIN) return;
    if (e.key === 'Escape') unpin();
    else if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
      e.preventDefault();
      const n = PIN.ser.pts.length;
      pin(PIN, Math.max(0, Math.min(n - 1, PIN.hover + (e.key === 'ArrowLeft' ? -1 : 1))));
    }
  });
  document.addEventListener('click', e => { if (PIN && !e.target.closest('.g')) unpin(); });
  // Redraw when the colour scheme changes (canvas colours come from CSS): by
  // the system setting or by the header button (theme.js).
  matchMedia('(prefers-color-scheme: dark)').addEventListener('change', () => graphs.forEach(draw));
  document.addEventListener('themechange', () => graphs.forEach(draw));

  // routeKey fills a target page's route key: the AS paths by letter.
  function routeKey(box) {
    routes(box.dataset.routes).then(rt => {
      if (!rt.aspaths.length) return;
      const items = [el('span', 'muted', 'routes, 10 days')];
      rt.aspaths.slice(0, 8).forEach((p, i) => {
        const sw = el('span', 'sw');
        sw.style.background = rcol(i);
        const it = el('span');
        it.append(sw, el('b', '', letter(i)), ' ', aspath(p));
        items.push(it);
      });
      if (rt.aspaths.length > 8) items.push(el('span', 'muted', '+' + (rt.aspaths.length - 8) + ' more'));
      box.replaceChildren(...items);
    }, () => {});
  }

  const graphs = [];
  document.addEventListener('DOMContentLoaded', () => {
    document.querySelectorAll('.g[data-target]').forEach(w => graphs.push(Graph(w)));
    document.querySelectorAll('.rkey[data-routes]').forEach(routeKey);
    // Server-rendered times are UTC; show them in local time like the graphs.
    document.querySelectorAll('time[datetime]').forEach(t => { t.textContent = ftime(Date.parse(t.dateTime) / 1000); });
  });
})();
