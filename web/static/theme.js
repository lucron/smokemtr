// Colour scheme: the system setting unless the viewer chose the other one with
// the header button. Only a choice that differs from the system setting is
// stored, so going back to it follows the system again. Loaded in <head>
// without defer, so the stored scheme applies before the first paint.
'use strict';
(function () {
  const KEY = 'smokemtr-theme';
  const root = document.documentElement;
  const sys = matchMedia('(prefers-color-scheme: dark)');
  const get = () => { try { return localStorage.getItem(KEY); } catch (e) { return null; } };
  const put = v => {
    try { if (v) localStorage.setItem(KEY, v); else localStorage.removeItem(KEY); } catch (e) { /* not stored */ }
  };
  const current = () => root.dataset.theme || (sys.matches ? 'dark' : 'light');

  const saved = get();
  if (saved === 'light' || saved === 'dark') root.dataset.theme = saved;

  function label(btn) {
    const other = current() === 'dark' ? 'light' : 'dark';
    btn.textContent = other === 'dark' ? '☾' : '☀';
    btn.title = 'Switch to ' + other + ' mode';
    btn.setAttribute('aria-label', btn.title);
  }

  document.addEventListener('DOMContentLoaded', () => {
    const btn = document.querySelector('.theme');
    if (!btn) return;
    label(btn);
    btn.hidden = false;
    btn.addEventListener('click', () => {
      const next = current() === 'dark' ? 'light' : 'dark';
      if (next === (sys.matches ? 'dark' : 'light')) { delete root.dataset.theme; put(null); }
      else { root.dataset.theme = next; put(next); }
      label(btn);
      document.dispatchEvent(new Event('themechange'));
    });
    sys.addEventListener('change', () => label(btn));
  });
})();
