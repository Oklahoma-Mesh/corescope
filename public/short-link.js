/* short-link.js — optional short links (config `shortLinks`, docs/deployment.md).
 *
 * Inert unless /api/config/client advertises shortLinks.enabled (roles.js sets
 * window.MC_SHORT_LINKS). The server shortens only this site's own hash
 * routes, through POST /api/shortlinks {route} -> {url, expiresAt}; it is the
 * authority on what may be shortened. PAGES below mirrors its list only to
 * decide where the controls are shown.
 *
 * Public API: window.ShortLink
 *   enabled()          -> boolean, valid once ready() has resolved
 *   ready()            -> Promise<boolean>
 *   shareable(route)   -> boolean, e.g. shareable(location.hash)
 *   create(route)      -> Promise<string>, the short URL
 *   copy(route, btn)   -> Promise<{url, copied}|null>, with feedback on btn
 */
(function () {
  'use strict';

  // !! Keep in sync with shortLinkPages in cmd/server/shortlinks.go
  // (tests/unit/test-short-link.js compares the two).
  var PAGES = ['home', 'packets', 'packet', 'map', 'live', 'channels', 'nodes', 'tools', 'traces',
    'observers', 'analytics', 'roles', 'compare', 'scope-audit', 'rx-coverage', 'perf', 'audio-lab'];
  var MAX_ROUTE_LEN = 1024;
  var CACHE_MAX = 50;
  var DONE_MS = 2000;
  var FAILED_MS = 3000;

  function noop() {}

  function enabled() { return window.MC_SHORT_LINKS === true; }

  function ready() {
    return Promise.resolve(window.MeshConfigReady).then(enabled, enabled);
  }

  function shareable(route) {
    if (typeof route !== 'string' || route.length > MAX_ROUTE_LEN || route.indexOf('#/') !== 0) return false;
    if (/[\s\u0000-\u001f\u007f-\u009f\\]/.test(route)) return false;
    var segments = route.slice(2).split('?')[0].split('/');
    if (PAGES.indexOf(segments[0]) === -1) return false;
    for (var i = 0; i < segments.length; i++) {
      var seg;
      try { seg = decodeURIComponent(segments[i]); } catch (e) { return false; }
      if (seg === '.' || seg === '..') return false;
    }
    return true;
  }

  // route -> Promise<url>. Sharing the same view twice costs one request;
  // a failed request is forgotten so the next click tries again.
  var cache = Object.create(null);
  var cacheSize = 0;

  function request(route) {
    return CSApi.fetch('/api/shortlinks', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ route: route })
    }).then(function (r) {
      return r.json().then(null, function () { return null; }).then(function (data) {
        if (r.ok && data && typeof data.url === 'string' && /^https?:\/\//i.test(data.url)) return data.url;
        if (r.status === 429) {
          var secs = parseInt(r.headers && r.headers.get('Retry-After'), 10);
          throw new Error('Too many short links, try again ' + (secs > 0 ? 'in ' + secs + ' s.' : 'later.'));
        }
        throw new Error((data && typeof data.error === 'string' && data.error) ||
          ('Could not create a short link (HTTP ' + r.status + ').'));
      });
    }, function () {
      throw new Error('Network error, try again.');
    });
  }

  function create(route) {
    if (!enabled()) return Promise.reject(new Error('Short links are not enabled on this site.'));
    if (!shareable(route)) return Promise.reject(new Error('This page cannot be shortened.'));
    if (cache[route]) return cache[route];
    if (cacheSize >= CACHE_MAX) { cache = Object.create(null); cacheSize = 0; }
    var p = request(route);
    cache[route] = p;
    cacheSize++;
    p.then(null, function () {
      if (cache[route] === p) { delete cache[route]; cacheSize--; }
    });
    return p;
  }

  function icon(id) {
    return '<svg class="ph-icon" aria-hidden="true" focusable="false"><use href="/icons/phosphor-sprite.svg#' + id + '"></use></svg>';
  }

  function notify(msg) {
    if (window.CSAuth && typeof window.CSAuth.notify === 'function') window.CSAuth.notify(msg);
  }

  // Icon-only buttons (the nav Share control) keep their width: the icon
  // changes and the text goes to the toast.
  function isCompact(btn) { return btn.getAttribute('data-short-link-compact') !== null; }

  // hold puts btn in its busy state and returns the function that restores it.
  function hold(btn) {
    if (!btn) return noop;
    var html = btn.innerHTML;
    var title = btn.getAttribute('title');
    btn._shortLinkBusy = true;
    btn.disabled = true;
    btn.setAttribute('aria-busy', 'true');
    if (!isCompact(btn)) btn.innerHTML = icon('ph-link') + ' Shortening…';
    return function restore() {
      btn.innerHTML = html;
      if (title === null) btn.removeAttribute('title'); else btn.setAttribute('title', title);
      btn.classList.remove('short-link-done', 'short-link-failed');
      btn.removeAttribute('aria-busy');
      btn.disabled = false;
      btn._shortLinkBusy = false;
    };
  }

  function showDone(btn, restore, url) {
    if (!btn) return;
    btn.classList.add('short-link-done');
    btn.innerHTML = icon('ph-check-circle') + (isCompact(btn) ? '' : ' Copied!');
    btn.setAttribute('title', 'Copied ' + url);
    if (isCompact(btn)) notify('Short link copied: ' + url);
    setTimeout(restore, DONE_MS);
  }

  function showFailed(btn, restore, msg) {
    notify(msg);
    if (!btn) return;
    btn.classList.add('short-link-failed');
    btn.innerHTML = icon('ph-warning') + (isCompact(btn) ? '' : ' Failed');
    btn.setAttribute('title', msg);
    setTimeout(restore, FAILED_MS);
  }

  // showManual is the last resort when the browser refuses both clipboard
  // paths: the link is shown, selected, to be copied by hand.
  function showManual(url) {
    var box = document.getElementById('shortLinkManual');
    var input = document.getElementById('shortLinkManualUrl');
    if (!box || !input) {
      box = document.createElement('div');
      box.id = 'shortLinkManual';
      box.className = 'short-link-manual';
      box.setAttribute('role', 'dialog');
      box.setAttribute('aria-label', 'Short link');
      var label = document.createElement('label');
      label.setAttribute('for', 'shortLinkManualUrl');
      label.textContent = 'Copying was blocked. Copy the short link here:';
      var row = document.createElement('div');
      row.className = 'short-link-manual-row';
      input = document.createElement('input');
      input.type = 'text';
      input.id = 'shortLinkManualUrl';
      input.readOnly = true;
      var close = document.createElement('button');
      close.type = 'button';
      close.className = 'short-link-manual-close';
      close.setAttribute('aria-label', 'Close');
      close.innerHTML = icon('ph-x');
      close.addEventListener('click', function () { box.hidden = true; });
      box.addEventListener('keydown', function (e) { if (e.key === 'Escape') box.hidden = true; });
      row.appendChild(input);
      row.appendChild(close);
      box.appendChild(label);
      box.appendChild(row);
      document.body.appendChild(box);
    }
    input.value = url;
    box.hidden = false;
    input.focus();
    input.select();
  }

  function legacyCopy(url) {
    return new Promise(function (resolve) {
      if (typeof window.copyToClipboard !== 'function') { resolve(false); return; }
      window.copyToClipboard(url, function () { resolve(true); }, function () { resolve(false); });
    });
  }

  // clipboardItemWrite starts the copy inside the click, before the link
  // exists: Safari allows a clipboard write after an await only when it was
  // begun in the user gesture with a promised value. Null when the browser
  // has no ClipboardItem or does not take promises in it.
  function clipboardItemWrite(urlPromise) {
    if (typeof window.ClipboardItem !== 'function' || !navigator.clipboard || typeof navigator.clipboard.write !== 'function') return null;
    try {
      var blob = urlPromise.then(function (url) { return new Blob([url], { type: 'text/plain' }); });
      blob.then(null, noop); // a failed request is reported by copy(), not as an unhandled rejection
      var item = new window.ClipboardItem({ 'text/plain': blob });
      return navigator.clipboard.write([item]).then(function () { return true; }, function () { return false; });
    } catch (e) {
      return null;
    }
  }

  function copy(route, btn) {
    if (btn && btn._shortLinkBusy) return Promise.resolve(null);
    var restore = hold(btn);
    var urlPromise = create(route);
    var written = clipboardItemWrite(urlPromise);
    return urlPromise.then(function (url) {
      var copied = written ? written.then(function (ok) { return ok || legacyCopy(url); }) : legacyCopy(url);
      return copied.then(function (ok) {
        if (ok) {
          showDone(btn, restore, url);
        } else {
          restore();
          showManual(url);
        }
        return { url: url, copied: ok };
      });
    }, function (err) {
      showFailed(btn, restore, (err && err.message) || 'Could not create a short link.');
      return null;
    });
  }

  // ── Share control in the page chrome ────────────────────────────────────
  // Two buttons, one visible at a time (short-link.css): in .nav-right on
  // desktop, and as a child of .top-nav at <=768px, where .nav-right is
  // hidden (bottom-nav.css).
  var shareButtons = [];

  function makeShareButton(id, extraClass) {
    var b = document.createElement('button');
    b.type = 'button';
    b.id = id;
    b.className = 'nav-btn short-link-share' + (extraClass ? ' ' + extraClass : '');
    b.setAttribute('data-short-link-compact', '');
    b.setAttribute('title', 'Copy a short link to this view');
    b.setAttribute('aria-label', 'Copy a short link to this view');
    b.innerHTML = icon('ph-share-network');
    b.addEventListener('click', function () {
      // Pages update the hash with replaceState, so read it now.
      if (!shareable(location.hash)) { syncShare(); return; }
      copy(location.hash, b);
    });
    return b;
  }

  function syncShare() {
    var show = enabled() && shareable(location.hash);
    for (var i = 0; i < shareButtons.length; i++) shareButtons[i].hidden = !show;
  }

  function mountShare() {
    if (shareButtons.length || !enabled()) return;
    var nav = document.querySelector('.top-nav');
    var right = nav && nav.querySelector('.nav-right');
    if (!nav || !right) return;
    var desktop = makeShareButton('shareLinkBtn', '');
    var phone = makeShareButton('shareLinkBtnPhone', 'short-link-share-phone');
    right.insertBefore(desktop, document.getElementById('searchToggle'));
    nav.appendChild(phone);
    shareButtons = [desktop, phone];
    syncShare();
    window.addEventListener('hashchange', syncShare);
    // .nav-right grew: let the Priority+ nav measure again (app.js).
    window.dispatchEvent(new Event('resize'));
  }

  ready().then(function (on) { if (on) mountShare(); });

  window.ShortLink = {
    PAGES: PAGES,
    enabled: enabled,
    ready: ready,
    shareable: shareable,
    create: create,
    copy: copy,
    // Unit-test hooks (tests/unit/test-short-link.js).
    _test: { mountShare: mountShare, syncShare: syncShare, showManual: showManual }
  };
})();
