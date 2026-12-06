'use strict';

(() => {
  const key = 'xpush.theme';
  const media = matchMedia('(prefers-color-scheme: dark)');
  const meta = document.querySelector('meta[name="theme-color"]');

  function normalize(value) {
    return value === 'light' || value === 'dark' ? value : 'system';
  }
  function read() {
    try { return normalize(localStorage.getItem(key)); } catch { return 'system'; }
  }
  let preference = read();

  function apply() {
    const dark = preference === 'dark' || (preference === 'system' && media.matches);
    document.documentElement.dataset.theme = dark ? 'dark' : 'light';
    meta.content = dark ? '#0c0d0f' : '#f3f4f6';
  }
  function change(value) {
    preference = normalize(value);
    apply();
    window.dispatchEvent(new Event('xpush-theme-change'));
  }

  apply();
  media.addEventListener('change', () => { if (preference === 'system') apply(); });
  window.addEventListener('storage', event => {
    if (event.key === key || event.key === null) change(read());
  });
  window.xpTheme = {
    pref: () => preference,
    set(value) {
      const next = normalize(value);
      try { localStorage.setItem(key, next); } catch { /* Keep the choice for this page. */ }
      change(next);
    },
  };
})();
