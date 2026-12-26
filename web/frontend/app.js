/* 墨阅 · 离线 EPUB 阅读前端 (vanilla JS, no build step) */
(function () {
  'use strict';

  /* ------------------------------------------------------------------ *
   * constants & tiny helpers
   * ------------------------------------------------------------------ */

  const THEMES = ['paper', 'celadon', 'night'];
  const FONTS = ['serif', 'sans', 'kai'];
  const DEFAULT_SETTINGS = Object.freeze({ theme: 'paper', font: 'serif', size: 19, line: 1.5 });
  const SETTINGS_STORAGE_KEY = 'moyue:settings:v1';
  const SAVE_DELAY = 600;          // ms, scroll progress throttle
  const SETTINGS_SAVE_DELAY = 350; // ms, settings debounce
  const RESTORE_TIMEOUT = 5000;    // ms, keep re-applying restored scroll while images settle

  const $ = function (id) { return document.getElementById(id); };
  const clamp = function (v, min, max) { return Math.min(max, Math.max(min, v)); };
  const round4 = function (v) { return Math.round(v * 10000) / 10000; };
  const round2 = function (v) { return Math.round(v * 100) / 100; };
  const round1 = function (v) { return Math.round(v * 10) / 10; };
  const toNumber = function (v, fallback) {
    const n = Number(v);
    return Number.isFinite(n) ? n : fallback;
  };

  /* All API/assets are resolved against document.baseURI (the <base> injected in index.html). */
  function resolveUrl(path) {
    try { return new URL(path, document.baseURI).href; } catch (_) { return path; }
  }

  async function api(path, options) {
    const opts = options || {};
    const url = resolveUrl(path);
    const method = opts.method || 'GET';
    const headers = Object.assign({}, opts.headers || {});
    let body = opts.body;
    if (body !== undefined && body !== null && !(body instanceof FormData) && typeof body !== 'string') {
      body = JSON.stringify(body);
      headers['Content-Type'] = 'application/json';
    }
    const fetchOpts = { method: method, headers: headers };
    if (body !== undefined && body !== null) fetchOpts.body = body;
    if (opts.keepalive) fetchOpts.keepalive = true;
    if (opts.signal) fetchOpts.signal = opts.signal;

    let res;
    try {
      res = await fetch(url, fetchOpts);
    } catch (err) {
      if (err && err.name === 'AbortError') throw err;
      throw new Error('网络连接失败，请稍后重试');
    }
    const text = await res.text();
    let data = null;
    if (text) {
      try { data = JSON.parse(text); } catch (_) { data = null; }
    }
    if (!res.ok) {
      const msg = data && typeof data.error === 'string' && data.error ? data.error : ('请求失败（' + res.status + '）');
      const error = new Error(msg);
      error.status = res.status;
      throw error;
    }
    if (data === null) {
      if (text) throw new Error('服务器返回了无法解析的数据');
      return null;
    }
    return data;
  }

  /* ------------------------------------------------------------------ *
   * normalizers
   * ------------------------------------------------------------------ */

  function normalizeSettings(raw) {
    const s = raw && typeof raw === 'object' ? raw : {};
    return {
      theme: THEMES.indexOf(s.theme) >= 0 ? s.theme : DEFAULT_SETTINGS.theme,
      font: FONTS.indexOf(s.font) >= 0 ? s.font : DEFAULT_SETTINGS.font,
      size: clamp(Math.round(toNumber(s.size, DEFAULT_SETTINGS.size)), 13, 40),
      line: clamp(round1(toNumber(s.line, DEFAULT_SETTINGS.line)), 1.2, 3),
    };
  }

  function normalizeProgress(raw) {
    const p = raw && typeof raw === 'object' ? raw : {};
    return {
      chapter: Math.max(0, Math.floor(toNumber(p.chapter, 0))),
      scroll: clamp(toNumber(p.scroll, 0), 0, 1),
      percent: clamp(toNumber(p.percent, 0), 0, 100), // backend uses 0..100
    };
  }

  function normalizeBook(raw) {
    const b = raw && typeof raw === 'object' ? raw : {};
    return {
      id: String(b.id === undefined || b.id === null ? '' : b.id),
      title: typeof b.title === 'string' && b.title.trim() ? b.title.trim() : '未命名',
      author: typeof b.author === 'string' ? b.author.trim() : '',
      cover: typeof b.cover === 'string' ? b.cover : '',
      chapterCount: Math.max(0, Math.floor(toNumber(b.chapterCount, 0))),
      progress: normalizeProgress(b.progress),
      updatedAt: b.updatedAt === undefined || b.updatedAt === null ? '' : String(b.updatedAt),
    };
  }

  function readCachedSettings() {
    try {
      const raw = localStorage.getItem(SETTINGS_STORAGE_KEY);
      if (raw) return normalizeSettings(JSON.parse(raw));
    } catch (_) { /* storage may be unavailable in a sandboxed iframe */ }
    return normalizeSettings(DEFAULT_SETTINGS);
  }

  /* ------------------------------------------------------------------ *
   * state
   * ------------------------------------------------------------------ */

  const state = {
    view: 'library',
    books: [],
    libraryFilter: '',
    libraryScroll: 0,
    libraryLoading: false,
    libraryLoaded: false,
    uploading: false,
    scanning: false,

    // reader
    bookId: null,
    book: null,
    chapters: [],
    chapterIndex: 0,
    chapterPos: 0,
    chapterLoaded: false,
    allowSave: false,
    loadToken: 0,
    chapterData: null,
    progressOverrides: new Map(),
    readerErrorKind: null,
    lastOpenArgs: null,
    lastChapterArgs: null,
    saveTimer: null,
    saveNotified: false,
    currentProgress: { chapter: 0, scroll: 0, percent: 0 },
    restore: { token: 0, active: false, frac: 0, timer: null },

    // settings
    settings: readCachedSettings(),
    settingsDirty: false,
    settingsTouched: false,
    settingsSaveTimer: null,

    // search
    bookSearchToken: 0,
    globalSearchToken: 0,
    lastBookQuery: '',
    lastGlobalQuery: '',

    // overlays
    openLayerName: null,
    lastFocus: null,
    confirmResolver: null,
  };

  let libraryToken = 0;
  let settingsSaving = false;
  let dragDepth = 0;

  const LAYER_IDS = {
    'toc': 'toc-layer',
    'book-search': 'book-search-layer',
    'global-search': 'global-search-layer',
    'settings': 'settings-layer',
  };

  /* ------------------------------------------------------------------ *
   * toasts
   * ------------------------------------------------------------------ */

  function toast(message, type) {
    const host = $('toast-host');
    if (!host) return;
    const item = document.createElement('div');
    item.className = 'toast' + (type ? ' ' + type : '');
    item.setAttribute('role', type === 'error' ? 'alert' : 'status');
    item.textContent = String(message === undefined || message === null ? '' : message);
    host.appendChild(item);
    while (host.children.length > 4) host.removeChild(host.firstElementChild);
    const lifetime = type === 'error' ? 4200 : 3000;
    setTimeout(function () {
      item.classList.add('leaving');
      setTimeout(function () {
        if (item.parentNode) item.parentNode.removeChild(item);
      }, 240);
    }, lifetime);
  }

  /* ------------------------------------------------------------------ *
   * layers (drawers / modal)
   * ------------------------------------------------------------------ */

  function getFocusable(container) {
    return Array.prototype.slice.call(
      container.querySelectorAll('button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])')
    ).filter(function (el) { return el.offsetParent !== null; });
  }

  function openLayer(name) {
    if (state.openLayerName === name) return;
    closeActiveLayer(false);
    const layer = $(LAYER_IDS[name]);
    if (!layer) return;
    state.lastFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    layer.hidden = false;
    state.openLayerName = name;

    if (name === 'toc') {
      const activeItem = layer.querySelector('.toc-item.active');
      if (activeItem && activeItem.scrollIntoView) {
        try { activeItem.scrollIntoView({ block: 'center' }); } catch (_) { activeItem.scrollIntoView(); }
      }
    }

    let focusTarget = null;
    if (name === 'book-search') focusTarget = $('book-search-input');
    else if (name === 'global-search') focusTarget = $('global-search-input');
    else if (name === 'toc') focusTarget = layer.querySelector('.toc-item.active') || layer.querySelector('[data-close]');
    else if (name === 'settings') focusTarget = layer.querySelector('.seg-btn.active') || layer.querySelector('[data-close]');

    if (focusTarget) {
      setTimeout(function () {
        try { focusTarget.focus({ preventScroll: true }); } catch (_) { try { focusTarget.focus(); } catch (_2) {} }
      }, 0);
    }
  }

  function closeActiveLayer(restoreFocus) {
    const name = state.openLayerName;
    if (!name) return;
    const layer = $(LAYER_IDS[name]);
    if (layer) layer.hidden = true;
    state.openLayerName = null;
    const previous = state.lastFocus;
    state.lastFocus = null;
    if (restoreFocus !== false && previous && document.contains(previous)) {
      try { previous.focus({ preventScroll: true }); } catch (_) { try { previous.focus(); } catch (_2) {} }
    }
  }

  function closeLayer(name) {
    if (state.openLayerName === name) closeActiveLayer(true);
  }

  function confirmDialog(options) {
    const opts = options || {};
    return new Promise(function (resolve) {
      const layer = $('confirm-layer');
      $('confirm-title').textContent = opts.title || '确认';
      $('confirm-message').textContent = opts.message || '';
      const okBtn = $('confirm-ok');
      okBtn.textContent = opts.confirmText || '确定';
      okBtn.classList.toggle('danger', opts.danger !== false);
      state.confirmResolver = resolve;
      layer.hidden = false;
      setTimeout(function () {
        try { okBtn.focus({ preventScroll: true }); } catch (_) { try { okBtn.focus(); } catch (_2) {} }
      }, 0);
    });
  }

  function resolveConfirm(ok) {
    const layer = $('confirm-layer');
    if (!layer || layer.hidden) return;
    layer.hidden = true;
    const resolve = state.confirmResolver;
    state.confirmResolver = null;
    if (resolve) resolve(!!ok);
  }

  function trapFocusIn(container, event) {
    if (!container) return;
    const focusables = getFocusable(container);
    if (!focusables.length) return;
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const active = document.activeElement;
    if (event.shiftKey) {
      if (active === first || !container.contains(active)) {
        event.preventDefault();
        try { last.focus(); } catch (_) {}
      }
    } else if (active === last || !container.contains(active)) {
      event.preventDefault();
      try { first.focus(); } catch (_) {}
    }
  }

  /* ------------------------------------------------------------------ *
   * settings
   * ------------------------------------------------------------------ */

  function applySettings() {
    const s = state.settings;
    const root = document.documentElement;
    root.setAttribute('data-theme', s.theme);
    root.setAttribute('data-font', s.font);
    root.style.setProperty('--read-size', s.size + 'px');
    root.style.setProperty('--read-line', String(s.line));
    try { localStorage.setItem(SETTINGS_STORAGE_KEY, JSON.stringify({ theme: s.theme, font: s.font, size: s.size, line: s.line })); } catch (_) {}
    syncSettingsControls();
  }

  function syncSettingsControls() {
    const s = state.settings;
    Array.prototype.forEach.call(document.querySelectorAll('[data-theme-value]'), function (btn) {
      const on = btn.getAttribute('data-theme-value') === s.theme;
      btn.classList.toggle('active', on);
      btn.setAttribute('aria-pressed', on ? 'true' : 'false');
    });
    Array.prototype.forEach.call(document.querySelectorAll('[data-font-value]'), function (btn) {
      const on = btn.getAttribute('data-font-value') === s.font;
      btn.classList.toggle('active', on);
      btn.setAttribute('aria-pressed', on ? 'true' : 'false');
    });
    const sizeRange = $('size-range');
    if (sizeRange) sizeRange.value = String(s.size);
    const lineRange = $('line-range');
    if (lineRange) lineRange.value = String(s.line);
    const sizeValue = $('size-value');
    if (sizeValue) sizeValue.textContent = String(s.size);
    const lineValue = $('line-value');
    if (lineValue) lineValue.textContent = s.line.toFixed(1);
  }

  function updateSettings(patch, options) {
    const persist = !options || options.persist !== false;
    state.settingsTouched = true;
    state.settings = normalizeSettings(Object.assign({}, state.settings, patch));
    applySettings();
    if (persist) scheduleSettingsSave();
  }

  function scheduleSettingsSave() {
    state.settingsDirty = true;
    clearTimeout(state.settingsSaveTimer);
    state.settingsSaveTimer = setTimeout(function () {
      state.settingsSaveTimer = null;
      saveSettings();
    }, SETTINGS_SAVE_DELAY);
  }

  async function saveSettings() {
    if (settingsSaving || !state.settingsDirty) return;
    state.settingsDirty = false;
    settingsSaving = true;
    const snapshot = Object.assign({}, state.settings);
    try {
      await api('api/settings', { method: 'PUT', body: snapshot });
    } catch (err) {
      toast('设置已生效，但未能保存到服务器：' + ((err && err.message) || '未知错误'), 'error');
    } finally {
      settingsSaving = false;
      if (state.settingsDirty) scheduleSettingsSave();
    }
  }

  async function loadSettings() {
    try {
      const data = await api('api/settings');
      if (state.settingsTouched) return;
      state.settings = normalizeSettings(data);
      applySettings();
    } catch (_) {
      // Keep cached/default settings; the library view surfaces connectivity errors.
      syncSettingsControls();
    }
  }

  /* ------------------------------------------------------------------ *
   * library
   * ------------------------------------------------------------------ */

  function setLibraryView(mode, message) {
    $('library-loading').hidden = mode !== 'loading';
    $('library-grid').hidden = mode !== 'content';
    $('library-error').hidden = mode !== 'error';
    $('library-empty').hidden = mode !== 'empty';
    $('library-nomatch').hidden = mode !== 'nomatch';
    if (mode === 'error') {
      $('library-error-message').textContent = message || '请稍后重试。';
    }
  }

  async function loadLibrary(options) {
    const opts = options || {};
    const silent = !!opts.silent && state.libraryLoaded;
    const token = ++libraryToken;
    state.libraryLoading = true;
    if (!silent) {
      setLibraryView('loading');
      $('library-count').textContent = '';
    }
    try {
      const data = await api('api/library');
      if (token !== libraryToken) return false;
      const list = data && Array.isArray(data.books) ? data.books : [];
      state.books = list.map(normalizeBook).filter(function (b) { return !!b.id; });
      state.progressOverrides.clear();
      state.libraryLoaded = true;
      renderLibrary();
      return true;
    } catch (err) {
      if (token !== libraryToken) return false;
      if (silent) {
        toast('刷新书库失败：' + ((err && err.message) || '未知错误'), 'error');
        return false;
      }
      state.libraryLoaded = false;
      setLibraryView('error', (err && err.message) || '请稍后重试。');
      $('library-count').textContent = '';
      return false;
    } finally {
      if (token === libraryToken) state.libraryLoading = false;
    }
  }

  function setBusyButtons() {
    const busy = state.uploading || state.scanning;
    ['upload-btn', 'empty-upload-btn'].forEach(function (id) {
      const btn = $(id);
      if (btn) btn.disabled = busy;
    });
    ['scan-btn', 'empty-scan-btn'].forEach(function (id) {
      const btn = $(id);
      if (btn) btn.disabled = busy;
    });
    const input = $('file-input');
    if (input) input.disabled = busy;
  }

  function buildBookCard(book) {
    const li = document.createElement('li');
    li.className = 'book-card';

    const open = document.createElement('button');
    open.type = 'button';
    open.className = 'book-open';
    open.setAttribute('data-book-id', book.id);
    open.setAttribute('aria-label', '打开《' + book.title + '》');

    const cover = document.createElement('span');
    cover.className = 'book-cover';
    cover.setAttribute('aria-hidden', 'true');

    const fallback = document.createElement('span');
    fallback.className = 'book-cover-fallback';
    const fallbackChar = document.createElement('span');
    fallbackChar.className = 'book-cover-char';
    fallbackChar.textContent = firstChar(book.title);
    fallback.appendChild(fallbackChar);
    fallback.hidden = !!book.cover;

    if (book.cover) {
      const img = document.createElement('img');
      img.alt = '';
      img.loading = 'lazy';
      img.decoding = 'async';
      img.src = resolveUrl(book.cover);
      img.addEventListener('load', function () { fallback.hidden = true; });
      img.addEventListener('error', function () {
        img.hidden = true;
        fallback.hidden = false;
      });
      cover.appendChild(img);
    }
    cover.appendChild(fallback);

    const info = document.createElement('span');
    info.className = 'book-info';

    const title = document.createElement('span');
    title.className = 'book-title';
    title.textContent = book.title;

    const meta = document.createElement('span');
    meta.className = 'book-meta';
    const author = document.createElement('span');
    author.className = 'book-author';
    author.textContent = book.author || '未知作者';
    const chapterCount = document.createElement('span');
    chapterCount.className = 'book-chapters';
    chapterCount.textContent = (book.chapterCount || 0) + ' 章';
    meta.appendChild(author);
    meta.appendChild(chapterCount);

    const progress = normalizeProgress(state.progressOverrides.get(book.id) || book.progress);
    const progressWrap = document.createElement('span');
    progressWrap.className = 'book-progress';
    const track = document.createElement('span');
    track.className = 'book-progress-track';
    const fill = document.createElement('i');
    fill.style.width = clamp(progress.percent, 0, 100).toFixed(1) + '%';
    track.appendChild(fill);
    const progressText = document.createElement('span');
    progressText.className = 'book-progress-text';
    progressText.textContent = '第 ' + (progress.chapter + 1) + ' 章 · ' + Math.round(progress.percent) + '%';
    progressWrap.appendChild(track);
    progressWrap.appendChild(progressText);

    info.appendChild(title);
    info.appendChild(meta);
    info.appendChild(progressWrap);

    open.appendChild(cover);
    open.appendChild(info);

    const del = document.createElement('button');
    del.type = 'button';
    del.className = 'book-delete';
    del.setAttribute('data-book-id', book.id);
    del.setAttribute('aria-label', '删除《' + book.title + '》');
    del.title = '删除';
    del.innerHTML = '<svg class="icon" viewBox="0 0 24 24" aria-hidden="true" focusable="false"><path d="M4 7h16"/><path d="M9.5 7V4.5h5V7"/><path d="M6.5 7 7.4 20h9.2L17.5 7"/><path d="M10 11v5.5M14 11v5.5"/></svg>';

    li.appendChild(open);
    li.appendChild(del);
    return li;
  }

  function firstChar(text) {
    const s = String(text || '').trim();
    if (!s) return '书';
    const chars = Array.from(s);
    return chars.length ? chars[0] : '书';
  }

  function renderLibrary() {
    const grid = $('library-grid');
    const countEl = $('library-count');
    grid.textContent = '';

    const books = state.books;
    if (!books.length) {
      countEl.textContent = '共 0 本';
      setLibraryView('empty');
      return;
    }

    const filter = state.libraryFilter.trim().toLowerCase();
    const visible = filter
      ? books.filter(function (b) { return (b.title + ' ' + b.author).toLowerCase().indexOf(filter) !== -1; })
      : books;
    countEl.textContent = filter ? ('匹配 ' + visible.length + ' / 共 ' + books.length + ' 本') : ('共 ' + books.length + ' 本');

    if (!visible.length) {
      setLibraryView('nomatch');
      return;
    }

    const frag = document.createDocumentFragment();
    visible.forEach(function (book) { frag.appendChild(buildBookCard(book)); });
    grid.appendChild(frag);
    setLibraryView('content');
  }

  function clearLibraryFilter() {
    state.libraryFilter = '';
    const input = $('library-search');
    input.value = '';
    $('library-search-clear').hidden = true;
    if (state.libraryLoaded) renderLibrary();
    try { input.focus(); } catch (_) {}
  }

  async function requestDeleteBook(bookId) {
    const book = state.books.filter(function (b) { return b.id === bookId; })[0];
    if (!book) return;
    const ok = await confirmDialog({
      title: '删除这本书？',
      message: '《' + book.title + '》将从书库中移除，阅读进度也会一并删除。此操作无法撤销。',
      confirmText: '删除',
      danger: true,
    });
    if (!ok) return;
    try {
      await api('api/books/' + encodeURIComponent(bookId), { method: 'DELETE' });
      state.books = state.books.filter(function (b) { return b.id !== bookId; });
      state.progressOverrides.delete(bookId);
      renderLibrary();
      toast('已删除《' + book.title + '》', 'success');
    } catch (err) {
      toast('删除失败：' + ((err && err.message) || '未知错误'), 'error');
    }
  }

  /* ------------------------------------------------------------------ *
   * upload & scan
   * ------------------------------------------------------------------ */

  function showUploadProgress(name, index, total, ratio) {
    const pct = clamp(Math.round(ratio * 100), 0, 100);
    $('upload-progress').hidden = false;
    $('upload-progress-label').textContent = '正在导入《' + name + '》' + (total > 1 ? '（' + (index + 1) + '/' + total + '）' : '');
    $('upload-progress-fill').style.width = pct + '%';
    $('upload-progress-percent').textContent = pct >= 100 ? '处理中' : (pct + '%');
  }

  function hideUploadProgress() {
    $('upload-progress').hidden = true;
    $('upload-progress-fill').style.width = '0%';
  }

  function uploadOne(file, onProgress) {
    return new Promise(function (resolve, reject) {
      const xhr = new XMLHttpRequest();
      xhr.open('POST', resolveUrl('api/upload'));
      xhr.responseType = 'text';
      xhr.upload.addEventListener('progress', function (e) {
        if (e.lengthComputable && e.total > 0) onProgress(e.loaded / e.total);
      });
      xhr.addEventListener('load', function () {
        let data = null;
        try { data = xhr.responseText ? JSON.parse(xhr.responseText) : null; } catch (_) { data = null; }
        if (xhr.status >= 200 && xhr.status < 300 && data && !data.error) resolve(data);
        else reject(new Error((data && data.error) || ('上传失败（' + xhr.status + '）')));
      });
      xhr.addEventListener('error', function () { reject(new Error('网络错误，上传失败')); });
      xhr.addEventListener('abort', function () { reject(new Error('上传已取消')); });
      const form = new FormData();
      form.append('file', file, file.name);
      xhr.send(form);
    });
  }

  async function runUpload(files, skipped) {
    let imported = 0;
    const errors = [];
    for (let i = 0; i < files.length; i++) {
      const file = files[i];
      showUploadProgress(file.name, i, files.length, 0);
      try {
        const result = await uploadOne(file, function (ratio) { showUploadProgress(file.name, i, files.length, ratio); });
        const n = result && Array.isArray(result.books) ? result.books.length : 1;
        if (n <= 0) throw new Error('未能导入该书');
        imported += n;
      } catch (err) {
        errors.push({ name: file.name, message: (err && err.message) || '上传失败' });
      }
    }
    hideUploadProgress();

    if (imported > 0) {
      await loadLibrary({ silent: state.libraryLoaded });
      const parts = ['已导入 ' + imported + ' 本书'];
      if (skipped > 0) parts.push('跳过 ' + skipped + ' 个非 EPUB 文件');
      toast(parts.join('，'), 'success');
    } else if (skipped > 0 && !errors.length) {
      toast('已跳过 ' + skipped + ' 个非 EPUB 文件', 'info');
    }
    if (errors.length) {
      const shown = errors.slice(0, 2).map(function (e) { return '《' + e.name + '》：' + e.message; }).join('；');
      const suffix = errors.length > 2 ? ' 等 ' + errors.length + ' 个文件' : '';
      toast('导入失败：' + shown + suffix, 'error');
    }
  }

  function uploadFiles(fileList) {
    if (state.view !== 'library') return;
    const files = Array.prototype.slice.call(fileList || []);
    if (!files.length) return;
    if (state.uploading || state.scanning) {
      toast('正在处理，请稍候…', 'info');
      return;
    }
    const epubs = files.filter(function (f) { return /\.epub$/i.test(f.name || ''); });
    const skipped = files.length - epubs.length;
    if (!epubs.length) {
      toast('请选择 .epub 格式的电子书文件', 'error');
      return;
    }
    state.uploading = true;
    setBusyButtons();
    runUpload(epubs, skipped)
      .catch(function (err) {
        hideUploadProgress();
        toast('导入失败：' + ((err && err.message) || '未知错误'), 'error');
      })
      .then(function () {
        state.uploading = false;
        setBusyButtons();
      });
  }

  async function scanLibrary() {
    if (state.uploading || state.scanning) return;
    state.scanning = true;
    setBusyButtons();
    try {
      const data = await api('api/scan', { method: 'POST' });
      const found = data && Array.isArray(data.books) ? data.books.length : 0;
      const ok = await loadLibrary({ silent: state.libraryLoaded });
      if (ok) toast(found > 0 ? ('扫描完成，发现 ' + found + ' 本书') : '扫描完成，书库没有变化', found > 0 ? 'success' : 'info');
    } catch (err) {
      toast('扫描失败：' + ((err && err.message) || '未知错误'), 'error');
    } finally {
      state.scanning = false;
      setBusyButtons();
    }
  }

  /* ------------------------------------------------------------------ *
   * drag & drop
   * ------------------------------------------------------------------ */

  function hasDraggedFiles(event) {
    const dt = event && event.dataTransfer;
    if (!dt) return false;
    const types = Array.prototype.slice.call(dt.types || []);
    return types.indexOf('Files') !== -1;
  }

  function resetDrop() {
    dragDepth = 0;
    const overlay = $('drop-overlay');
    if (overlay) overlay.hidden = true;
  }

  /* ------------------------------------------------------------------ *
   * reader: DOM rendering
   * ------------------------------------------------------------------ */

  function setReaderTitle(title) {
    const el = $('reader-book-title');
    const value = title || '墨阅';
    el.textContent = value;
    el.title = value;
  }

  function bookTitleFromList(bookId) {
    for (let i = 0; i < state.books.length; i++) {
      if (state.books[i].id === bookId) return state.books[i].title;
    }
    return '';
  }

  function showReaderLoading(show) {
    $('reader-loading').hidden = !show;
    if (show) $('reader-error').hidden = true;
  }

  function hideReaderError() {
    $('reader-error').hidden = true;
    state.readerErrorKind = null;
  }

  function showReaderError(message, kind) {
    $('reader-loading').hidden = true;
    $('chapter').hidden = true;
    $('reader-error').hidden = false;
    $('reader-error-message').textContent = message || '加载失败';
    state.readerErrorKind = kind || 'chapter';
    $('reader-retry-btn').hidden = kind === 'empty';
    $('status-text').textContent = kind === 'empty' ? '暂无可读章节' : '加载失败';
    $('status-bar-fill').style.width = '0%';
  }

  function retryReader() {
    if (state.view !== 'reader') return;
    if (state.readerErrorKind === 'book' && state.bookId) {
      const args = state.lastOpenArgs || {};
      openBook(state.bookId, { chapter: args.chapter, query: args.query, push: false });
    } else if (state.readerErrorKind === 'chapter') {
      const args = state.lastChapterArgs;
      if (args) loadChapter(args.index, args.opts);
    }
  }

  function findChapterByIndex(chapters, index) {
    for (let i = 0; i < chapters.length; i++) {
      if (chapters[i].index === index) return { chapter: chapters[i], position: i };
    }
    if (Number.isInteger(index) && index >= 0 && index < chapters.length) {
      return { chapter: chapters[index], position: index };
    }
    return null;
  }

  function chapterTitleForIndex(index) {
    const found = findChapterByIndex(state.chapters, index);
    if (found) return found.chapter.title || ('第 ' + (found.position + 1) + ' 章');
    return '第 ' + (index + 1) + ' 章';
  }

  function renderToc(chapters) {
    const list = $('toc-list');
    list.textContent = '';
    $('toc-count').textContent = chapters.length ? chapters.length + ' 章' : '';
    if (!chapters.length) {
      $('toc-empty').hidden = false;
      return;
    }
    $('toc-empty').hidden = true;
    const frag = document.createDocumentFragment();
    chapters.forEach(function (ch, i) {
      const li = document.createElement('li');
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'toc-item';
      btn.setAttribute('data-chapter', String(ch.index));
      btn.style.setProperty('--lvl', String(clamp(ch.level || 0, 0, 6)));
      const no = document.createElement('span');
      no.className = 'toc-no';
      no.textContent = String(i + 1);
      const title = document.createElement('span');
      title.className = 'toc-title';
      title.textContent = ch.title || ('第 ' + (i + 1) + ' 章');
      btn.appendChild(no);
      btn.appendChild(title);
      li.appendChild(btn);
      frag.appendChild(li);
    });
    list.appendChild(frag);
  }

  function updateTocActive() {
    Array.prototype.forEach.call($('toc-list').querySelectorAll('.toc-item'), function (item) {
      const active = Number(item.getAttribute('data-chapter')) === state.chapterIndex;
      item.classList.toggle('active', active);
      if (active) item.setAttribute('aria-current', 'location');
      else item.removeAttribute('aria-current');
    });
  }

  function chapterNavTarget(value) {
    if (value === null || value === undefined || value === '') return null;
    const n = Number(value);
    if (!Number.isFinite(n) || n < 0) return null;
    return findChapterByIndex(state.chapters, n) ? n : null;
  }

  function updateChapterNav(data) {
    const prevBtn = $('prev-btn');
    const nextBtn = $('next-btn');
    const prev = data ? chapterNavTarget(data.prev) : null;
    const next = data ? chapterNavTarget(data.next) : null;
    prevBtn.disabled = prev === null;
    nextBtn.disabled = next === null;
    if (prev === null) prevBtn.removeAttribute('data-chapter');
    else prevBtn.setAttribute('data-chapter', String(prev));
    if (next === null) nextBtn.removeAttribute('data-chapter');
    else nextBtn.setAttribute('data-chapter', String(next));
  }

  function goPrevNext(direction) {
    if (state.view !== 'reader' || !state.chapterLoaded || !state.chapterData) return;
    const value = direction < 0 ? state.chapterData.prev : state.chapterData.next;
    const target = chapterNavTarget(value);
    if (target !== null) loadChapter(target, { restoreScroll: 0 });
  }

  /* Build a safe fragment from sanitized chapter HTML.
     The backend already sanitizes; this is defence in depth:
     - drop active/embedded elements
     - drop inline event handlers, inline styles and javascript: URLs
     - wrap tables for horizontal scrolling
     - open external links in a new tab */
  function buildChapterFragment(html, chapterTitle) {
    const tpl = document.createElement('template');
    tpl.innerHTML = typeof html === 'string' ? html : '';
    const root = tpl.content;

    Array.prototype.slice.call(root.querySelectorAll('script, style, iframe, frame, frameset, object, embed, form, input, button, textarea, select, option, link, meta, base, noscript')).forEach(function (el) {
      if (el.parentNode) el.parentNode.removeChild(el);
    });

    Array.prototype.slice.call(root.querySelectorAll('*')).forEach(function (el) {
      Array.prototype.slice.call(el.attributes).forEach(function (attr) {
        const name = attr.name.toLowerCase();
        if (name.indexOf('on') === 0 || name === 'style' || name === 'srcdoc') {
          el.removeAttribute(attr.name);
          return;
        }
        if (name === 'href' || name === 'src' || name === 'xlink:href' || name === 'action' || name === 'formaction' || name === 'poster') {
          const value = String(attr.value || '').trim();
          if (/^(javascript|vbscript):/i.test(value) || /^data:text\/html/i.test(value)) el.removeAttribute(attr.name);
        }
      });
    });

    Array.prototype.slice.call(root.querySelectorAll('table')).forEach(function (table) {
      const parent = table.parentElement;
      if (parent && parent.classList && parent.classList.contains('table-wrap')) return;
      const wrap = document.createElement('div');
      wrap.className = 'table-wrap';
      if (table.parentNode) {
        table.parentNode.insertBefore(wrap, table);
        wrap.appendChild(table);
      }
    });

    Array.prototype.slice.call(root.querySelectorAll('a[href]')).forEach(function (a) {
      const href = a.getAttribute('href') || '';
      if (!href || href.charAt(0) === '#') return;
      if (/^https?:\/\//i.test(href) || /^\/\//.test(href)) {
        a.setAttribute('target', '_blank');
        a.setAttribute('rel', 'noopener noreferrer');
      }
    });

    /* Many EPUB bodies repeat the chapter title as their first heading. */
    const first = root.firstElementChild;
    if (first && chapterTitle && /^H[1-3]$/.test(first.tagName)) {
      const firstText = String(first.textContent || '').replace(/\s+/g, '');
      const want = String(chapterTitle).replace(/\s+/g, '');
      if (firstText && firstText === want) first.remove();
    }
    return root;
  }

  function renderChapter(data) {
    const pos = state.chapterPos >= 0 ? state.chapterPos : 0;
    const title = data.title || ('第 ' + (pos + 1) + ' 章');
    $('chapter-title').textContent = title;
    const body = $('chapter-body');
    body.textContent = '';
    body.appendChild(buildChapterFragment(data.html, data.title || ''));
    $('chapter').hidden = false;
    showReaderLoading(false);
    hideReaderError();
    updateChapterNav(data);
    updateTocActive();
    const bookTitle = state.book ? state.book.title : '墨阅';
    document.title = title + ' · ' + bookTitle + ' · 墨阅';
  }

  /* ------------------------------------------------------------------ *
   * reader: progress
   * ------------------------------------------------------------------ */

  function computeScrollRatio() {
    const doc = document.documentElement;
    const max = Math.max(1, doc.scrollHeight - window.innerHeight);
    return clamp((window.scrollY || window.pageYOffset || 0) / max, 0, 1);
  }

  function computeOverallPercent(chapterPos, scroll) {
    const count = state.chapters.length || 1;
    const pos = chapterPos >= 0 ? chapterPos : 0;
    return clamp(((pos + clamp(scroll, 0, 1)) / count) * 100, 0, 100);
  }

  function readCurrentProgress() {
    const scroll = computeScrollRatio();
    return {
      chapter: state.chapterIndex,
      scroll: scroll,
      percent: computeOverallPercent(state.chapterPos, scroll),
    };
  }

  function updateStatus() {
    if (!state.chapterLoaded) return null;
    const p = readCurrentProgress();
    state.currentProgress = p;
    const count = state.chapters.length || 1;
    const pos = state.chapterPos >= 0 ? state.chapterPos : 0;
    $('status-text').textContent = '第 ' + (pos + 1) + '/' + count + ' 章 · 本章 ' + Math.round(p.scroll * 100) + '% · 全书 ' + Math.round(p.percent) + '%';
    $('status-bar-fill').style.width = p.percent.toFixed(1) + '%';
    return p;
  }

  const progressQueue = { busy: false, pending: null };

  async function putProgress(bookId, p, keepalive) {
    /* percent is 0..100 per the backend contract; scroll is 0..1 within the chapter. */
    const body = JSON.stringify({ chapter: p.chapter, scroll: round4(p.scroll), percent: round2(p.percent) });
    try {
      const res = await fetch(resolveUrl('api/books/' + encodeURIComponent(bookId) + '/progress'), {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: body,
        keepalive: !!keepalive,
      });
      if (!res.ok) throw new Error('HTTP ' + res.status);
      if (state.bookId === bookId) state.saveNotified = false;
    } catch (_) {
      if (state.bookId === bookId && !state.saveNotified) {
        state.saveNotified = true;
        toast('进度保存失败，请检查网络连接', 'error');
      }
    }
  }

  function enqueueProgress(bookId, p, keepalive) {
    const item = { bookId: bookId, chapter: p.chapter, scroll: p.scroll, percent: p.percent };
    if (keepalive) {
      /* pagehide / visibilitychange: send immediately, do not wait for the queue. */
      putProgress(item.bookId, item, true);
      return;
    }
    progressQueue.pending = item;
    pumpProgressQueue();
  }

  async function pumpProgressQueue() {
    if (progressQueue.busy) return;
    progressQueue.busy = true;
    while (progressQueue.pending) {
      const item = progressQueue.pending;
      progressQueue.pending = null;
      await putProgress(item.bookId, item, false);
    }
    progressQueue.busy = false;
  }

  function scheduleProgressSave() {
    clearTimeout(state.saveTimer);
    state.saveTimer = setTimeout(function () {
      state.saveTimer = null;
      queueCurrentProgress(false);
    }, SAVE_DELAY);
  }

  function rememberProgress(bookId, p) {
    if (!bookId) return;
    state.progressOverrides.set(bookId, {
      chapter: p.chapter,
      scroll: p.scroll,
      percent: p.percent,
    });
  }

  function queueCurrentProgress(keepalive) {
    if (!state.bookId || !state.chapterLoaded) return;
    const p = readCurrentProgress();
    state.currentProgress = p;
    rememberProgress(state.bookId, p);
    enqueueProgress(state.bookId, p, !!keepalive);
  }

  function flushActiveProgress(keepalive) {
    if (state.view !== 'reader' || !state.chapterLoaded || !state.bookId || !state.allowSave) return;
    clearTimeout(state.saveTimer);
    state.saveTimer = null;
    const p = readCurrentProgress();
    state.currentProgress = p;
    rememberProgress(state.bookId, p);
    enqueueProgress(state.bookId, p, !!keepalive);
  }

  function handleReaderScroll() {
    if (state.view !== 'reader' || !state.chapterLoaded) return;
    updateStatus();
    if (!state.allowSave) return;
    scheduleProgressSave();
  }

  /* ------------------------------------------------------------------ *
   * reader: scroll restore & search highlight
   * ------------------------------------------------------------------ */

  function applyScrollFraction(frac) {
    const doc = document.documentElement;
    const max = Math.max(0, doc.scrollHeight - window.innerHeight);
    window.scrollTo(0, Math.round(clamp(frac, 0, 1) * max));
  }

  function cancelRestore() {
    if (state.restore.timer) {
      clearTimeout(state.restore.timer);
      state.restore.timer = null;
    }
    state.restore.active = false;
  }

  function setupScrollRestore(token, frac) {
    cancelRestore();
    state.restore = { token: token, active: frac > 0, frac: frac, timer: null };
    if (frac <= 0) return;
    const reapply = function () {
      if (state.view === 'reader' && state.restore.active && state.restore.token === token) {
        applyScrollFraction(frac);
        updateStatus();
      }
    };
    Array.prototype.forEach.call($('chapter-body').querySelectorAll('img'), function (img) {
      if (img.complete) return;
      img.addEventListener('load', reapply, { once: true });
      img.addEventListener('error', reapply, { once: true });
    });
    state.restore.timer = setTimeout(function () {
      state.restore.timer = null;
      if (state.restore.token === token) state.restore.active = false;
    }, RESTORE_TIMEOUT);
  }

  function escapeRegExp(s) {
    return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  }

  function removeSearchMarks(root) {
    const marks = root.querySelectorAll('mark.search-hit');
    if (!marks.length) return;
    Array.prototype.forEach.call(marks, function (mark) {
      const parent = mark.parentNode;
      if (!parent) return;
      parent.replaceChild(document.createTextNode(mark.textContent || ''), mark);
      parent.normalize();
    });
  }

  /* Highlight every occurrence of query in the rendered chapter by walking text nodes.
     Never touches markup, so tags and attributes are preserved. */
  function highlightInChapter(query) {
    const root = $('chapter-body');
    removeSearchMarks(root);
    const q = String(query || '').trim();
    if (!q) return 0;
    let re;
    try { re = new RegExp(escapeRegExp(q), 'gi'); } catch (_) { return 0; }

    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
      acceptNode: function (node) {
        if (!node.nodeValue || !node.nodeValue.trim()) return NodeFilter.FILTER_REJECT;
        const parent = node.parentElement;
        if (!parent) return NodeFilter.FILTER_REJECT;
        if (parent.closest && parent.closest('script, style, noscript, mark.search-hit, textarea')) return NodeFilter.FILTER_REJECT;
        return NodeFilter.FILTER_ACCEPT;
      },
    });
    const nodes = [];
    while (walker.nextNode()) nodes.push(walker.currentNode);

    let count = 0;
    nodes.forEach(function (node) {
      const text = node.nodeValue;
      re.lastIndex = 0;
      let match, last = 0, found = false;
      const frag = document.createDocumentFragment();
      while ((match = re.exec(text)) !== null) {
        if (!match[0]) { re.lastIndex++; continue; }
        found = true;
        if (match.index > last) frag.appendChild(document.createTextNode(text.slice(last, match.index)));
        const mark = document.createElement('mark');
        mark.className = 'search-hit';
        mark.textContent = match[0];
        frag.appendChild(mark);
        last = match.index + match[0].length;
        count++;
      }
      if (!found) return;
      if (last < text.length) frag.appendChild(document.createTextNode(text.slice(last)));
      if (node.parentNode) node.parentNode.replaceChild(frag, node);
    });
    return count;
  }

  /* ------------------------------------------------------------------ *
   * reader: open / chapter loading
   * ------------------------------------------------------------------ */

  async function openBook(rawBookId, options) {
    const opts = options || {};
    if (rawBookId === undefined || rawBookId === null || rawBookId === '') return;
    const bookId = String(rawBookId);

    if (state.view === 'reader') flushActiveProgress(false);

    if (opts.push !== false) {
      try {
        history.pushState({ view: 'reader', bookId: bookId }, '', location.pathname + location.search + '#book/' + encodeURIComponent(bookId));
      } catch (_) { /* history may be restricted inside an iframe */ }
    }

    closeActiveLayer(false);
    resolveConfirm(false);

    if (state.view !== 'reader') state.libraryScroll = window.scrollY || 0;

    state.view = 'reader';
    state.bookId = bookId;
    state.book = null;
    state.chapters = [];
    state.chapterIndex = 0;
    state.chapterPos = 0;
    state.chapterLoaded = false;
    state.allowSave = false;
    state.chapterData = null;
    state.readerErrorKind = null;
    state.lastOpenArgs = { chapter: opts.chapter, query: opts.query };
    state.lastChapterArgs = null;
    state.saveNotified = false;
    state.currentProgress = { chapter: 0, scroll: 0, percent: 0 };
    clearTimeout(state.saveTimer);
    state.saveTimer = null;
    cancelRestore();

    $('library-view').hidden = true;
    $('reader-view').hidden = false;
    resetBookSearchPanel();
    renderToc([]);
    updateChapterNav(null);
    $('chapter-title').textContent = '';
    $('chapter-body').textContent = '';
    $('chapter').hidden = true;
    $('status-text').textContent = '正在加载…';
    $('status-bar-fill').style.width = '0%';
    setReaderTitle(bookTitleFromList(bookId) || '墨阅');
    showReaderLoading(true);
    window.scrollTo(0, 0);

    const token = ++state.loadToken;
    try {
      const data = await api('api/books/' + encodeURIComponent(bookId));
      if (token !== state.loadToken || state.bookId !== bookId) return;

      const rawBook = data && data.book && typeof data.book === 'object' ? data.book : {};
      const book = normalizeBook(Object.assign({}, rawBook, { id: bookId }));
      const rawChapters = data && Array.isArray(data.chapters) ? data.chapters : [];
      const chapters = rawChapters.map(function (c, i) {
        const obj = c && typeof c === 'object' ? c : {};
        const idx = toNumber(obj.index, i);
        return {
          index: Number.isFinite(idx) ? idx : i,
          title: typeof obj.title === 'string' && obj.title.trim() ? obj.title : ('第 ' + (i + 1) + ' 章'),
          level: clamp(Math.floor(toNumber(obj.level, 0)), 0, 6),
        };
      });
      if (!book.chapterCount && chapters.length) book.chapterCount = chapters.length;

      state.book = book;
      state.chapters = chapters;
      setReaderTitle(book.title);
      document.title = book.title + ' · 墨阅';
      $('book-search-book-title').textContent = book.title;
      renderToc(chapters);

      const progress = normalizeProgress(data && data.progress ? data.progress : book.progress);
      const explicit = opts.chapter !== undefined && opts.chapter !== null && Number.isFinite(Number(opts.chapter));
      let target = null;
      let restoreScroll = 0;
      if (explicit) {
        target = findChapterByIndex(chapters, Number(opts.chapter));
        if (!target && chapters.length) target = { chapter: chapters[0], position: 0 };
        restoreScroll = 0;
      } else {
        const found = findChapterByIndex(chapters, progress.chapter);
        target = found || (chapters.length ? { chapter: chapters[0], position: 0 } : null);
        restoreScroll = found ? progress.scroll : 0;
      }

      if (!target) {
        showReaderError('这本书没有可读章节。', 'empty');
        return;
      }
      await loadChapter(target.chapter.index, { restoreScroll: restoreScroll, query: opts.query || '' });
    } catch (err) {
      if (token !== state.loadToken || state.bookId !== bookId) return;
      showReaderError('加载书籍失败：' + ((err && err.message) || '未知错误'), 'book');
    }
  }

  async function loadChapter(rawIndex, options) {
    const opts = options || {};
    if (!state.bookId) return;
    const index = Number(rawIndex);
    if (!Number.isFinite(index)) return;
    const found = findChapterByIndex(state.chapters, index);
    if (!found) return;
    const chapter = found.chapter;

    /* Persist the current chapter/position before moving away. */
    if (state.chapterLoaded && state.allowSave) flushActiveProgress(false);
    clearTimeout(state.saveTimer);
    state.saveTimer = null;
    state.allowSave = false;
    state.chapterLoaded = false;
    cancelRestore();
    state.lastChapterArgs = { index: chapter.index, opts: { restoreScroll: opts.restoreScroll, query: opts.query } };

    const token = ++state.loadToken;
    showReaderLoading(true);
    $('chapter').hidden = true;
    hideReaderError();
    window.scrollTo(0, 0);
    $('status-text').textContent = '正在加载…';
    $('status-bar-fill').style.width = '0%';

    try {
      const data = await api('api/books/' + encodeURIComponent(state.bookId) + '/chapters/' + encodeURIComponent(chapter.index));
      if (token !== state.loadToken) return;

      let effIndex = chapter.index;
      if (data && data.index !== undefined && data.index !== null && Number.isFinite(Number(data.index))) {
        effIndex = Number(data.index);
      }
      let pos = -1;
      for (let i = 0; i < state.chapters.length; i++) {
        if (state.chapters[i].index === effIndex) { pos = i; break; }
      }
      if (pos < 0) pos = found.position;
      state.chapterIndex = effIndex;
      state.chapterPos = pos;

      state.chapterData = {
        index: effIndex,
        title: data && typeof data.title === 'string' && data.title.trim() ? data.title : chapter.title,
        html: data && typeof data.html === 'string' ? data.html : '',
        prev: data ? data.prev : null,
        next: data ? data.next : null,
        charCount: data ? toNumber(data.charCount, 0) : 0,
      };

      renderChapter(state.chapterData);
      state.chapterLoaded = true;

      const frac = opts.restoreScroll === undefined || opts.restoreScroll === null
        ? 0
        : clamp(toNumber(opts.restoreScroll, 0), 0, 1);
      state.currentProgress = { chapter: effIndex, scroll: frac, percent: computeOverallPercent(pos, frac) };

      window.scrollTo(0, 0);
      applyScrollFraction(frac);
      state.allowSave = true;
      updateStatus();
      setupScrollRestore(token, frac);

      if (opts.query) {
        const query = String(opts.query);
        const hits = highlightInChapter(query);
        if (hits > 0) {
          cancelRestore();
          const first = $('chapter-body').querySelector('mark.search-hit');
          if (first) {
            try { first.scrollIntoView({ block: 'center', inline: 'nearest' }); } catch (_) { try { first.scrollIntoView(); } catch (_2) {} }
          }
          updateStatus();
        } else {
          toast('已打开章节，但未找到「' + query + '」的可高亮文字', 'info');
        }
      }

      if (state.allowSave) queueCurrentProgress(false);
    } catch (err) {
      if (token !== state.loadToken) return;
      state.allowSave = false;
      state.chapterLoaded = false;
      showReaderError('章节加载失败：' + ((err && err.message) || '未知错误'), 'chapter');
    }
  }

  function handleReaderBack() {
    if (history.state && history.state.view === 'reader') {
      try { history.back(); } catch (_) { showLibrary(); }
    } else {
      try { history.replaceState(null, '', location.pathname + location.search); } catch (_) {}
      showLibrary();
    }
  }

  function showLibrary() {
    if (state.view !== 'reader' && $('library-view').hidden === false) return;
    if (state.view === 'reader') flushActiveProgress(false);
    clearTimeout(state.saveTimer);
    state.saveTimer = null;
    cancelRestore();
    state.view = 'library';
    state.loadToken++;
    state.chapterLoaded = false;
    state.allowSave = false;
    closeActiveLayer(false);
    resolveConfirm(false);
    $('reader-view').hidden = true;
    $('library-view').hidden = false;
    document.title = '墨阅 · 轻量 EPUB 阅读';
    if (state.libraryLoaded) renderLibrary();
    const y = state.libraryScroll || 0;
    requestAnimationFrame(function () {
      try { window.scrollTo(0, y); } catch (_) {}
    });
  }

  function hashBookId() {
    const hash = location.hash || '';
    if (hash.indexOf('#book/') !== 0) return null;
    const raw = hash.slice(6);
    if (!raw) return null;
    try { return decodeURIComponent(raw); } catch (_) { return raw; }
  }

  /* ------------------------------------------------------------------ *
   * search panels
   * ------------------------------------------------------------------ */

  function panelMessage(el, message, options) {
    const opts = options || {};
    el.textContent = '';
    el.classList.toggle('is-error', !!opts.error);
    if (opts.loading) {
      const row = document.createElement('span');
      row.className = 'panel-loading';
      const sp = document.createElement('span');
      sp.className = 'spinner small';
      sp.setAttribute('aria-hidden', 'true');
      const txt = document.createElement('span');
      txt.textContent = message || '正在搜索…';
      row.appendChild(sp);
      row.appendChild(txt);
      el.appendChild(row);
    } else if (opts.error) {
      const txt = document.createElement('span');
      txt.className = 'panel-error-text';
      txt.textContent = message || '搜索失败';
      el.appendChild(txt);
      if (typeof opts.onRetry === 'function') {
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'btn';
        btn.textContent = '重试';
        btn.addEventListener('click', opts.onRetry);
        el.appendChild(btn);
      }
    } else {
      el.textContent = message || '';
    }
  }

  function appendHighlighted(target, text, query) {
    const q = String(query || '').trim();
    const value = String(text === undefined || text === null ? '' : text);
    if (!q) {
      target.appendChild(document.createTextNode(value));
      return;
    }
    let re;
    try { re = new RegExp(escapeRegExp(q), 'gi'); } catch (_) {
      target.appendChild(document.createTextNode(value));
      return;
    }
    let last = 0;
    let match;
    while ((match = re.exec(value)) !== null) {
      if (!match[0]) { re.lastIndex++; continue; }
      if (match.index > last) target.appendChild(document.createTextNode(value.slice(last, match.index)));
      const mark = document.createElement('mark');
      mark.textContent = match[0];
      target.appendChild(mark);
      last = match.index + match[0].length;
    }
    if (last < value.length) target.appendChild(document.createTextNode(value.slice(last)));
  }

  function resetBookSearchPanel() {
    state.bookSearchToken++;
    state.lastBookQuery = '';
    $('book-search-book-title').textContent = '';
    $('book-search-input').value = '';
    $('book-search-clear').hidden = true;
    $('book-search-results').textContent = '';
    $('book-search-results').hidden = true;
    panelMessage($('book-search-status'), '输入关键词，搜索本书全文。');
  }

  function renderBookSearchResults(results, query) {
    const ul = $('book-search-results');
    ul.textContent = '';
    const frag = document.createDocumentFragment();
    results.forEach(function (res) {
      if (!res) return;
      const chapter = Number(res.chapter);
      if (!Number.isFinite(chapter)) return;
      const li = document.createElement('li');
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'result-item';
      btn.setAttribute('data-chapter', String(chapter));
      const titleEl = document.createElement('span');
      titleEl.className = 'result-chapter';
      titleEl.textContent = (res.title && String(res.title).trim()) || chapterTitleForIndex(chapter);
      const snippetEl = document.createElement('span');
      snippetEl.className = 'result-snippet';
      appendHighlighted(snippetEl, res.snippet || '', query);
      btn.appendChild(titleEl);
      btn.appendChild(snippetEl);
      li.appendChild(btn);
      frag.appendChild(li);
    });
    ul.appendChild(frag);
  }

  async function runBookSearch(rawQuery) {
    const query = String(rawQuery || '').trim();
    state.lastBookQuery = query;
    const token = ++state.bookSearchToken;
    const resultsEl = $('book-search-results');
    const statusEl = $('book-search-status');
    resultsEl.textContent = '';
    resultsEl.hidden = true;
    $('book-search-clear').hidden = !query;

    if (!query) {
      panelMessage(statusEl, '输入关键词，搜索本书全文。');
      return;
    }
    if (!state.bookId) {
      panelMessage(statusEl, '还没有打开书籍。');
      return;
    }
    panelMessage(statusEl, '正在搜索「' + query + '」…', { loading: true });
    try {
      const data = await api('api/books/' + encodeURIComponent(state.bookId) + '/search?q=' + encodeURIComponent(query));
      if (token !== state.bookSearchToken) return;
      const results = data && Array.isArray(data.results) ? data.results : [];
      if (!results.length) {
        panelMessage(statusEl, '没有找到包含「' + query + '」的内容。');
        return;
      }
      panelMessage(statusEl, '找到 ' + results.length + ' 条结果，点击可跳转到对应章节。');
      renderBookSearchResults(results, query);
      resultsEl.hidden = false;
    } catch (err) {
      if (token !== state.bookSearchToken) return;
      panelMessage(statusEl, '搜索失败：' + ((err && err.message) || '未知错误'), {
        error: true,
        onRetry: function () { runBookSearch(query); },
      });
    }
  }

  function renderGlobalSearchResults(results, query) {
    const ul = $('global-search-results');
    ul.textContent = '';
    const frag = document.createDocumentFragment();
    results.forEach(function (res) {
      if (!res) return;
      const bookId = String(res.bookId === undefined || res.bookId === null ? '' : res.bookId);
      const chapter = Number(res.chapter);
      if (!bookId || !Number.isFinite(chapter)) return;
      const li = document.createElement('li');
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'result-item';
      btn.setAttribute('data-book-id', bookId);
      btn.setAttribute('data-chapter', String(chapter));
      const bookEl = document.createElement('span');
      bookEl.className = 'result-book';
      bookEl.textContent = String(res.bookTitle || '未知书籍');
      const titleEl = document.createElement('span');
      titleEl.className = 'result-chapter';
      titleEl.textContent = String(res.title || ('第 ' + (chapter + 1) + ' 章'));
      const snippetEl = document.createElement('span');
      snippetEl.className = 'result-snippet';
      appendHighlighted(snippetEl, res.snippet || '', query);
      btn.appendChild(bookEl);
      btn.appendChild(titleEl);
      btn.appendChild(snippetEl);
      li.appendChild(btn);
      frag.appendChild(li);
    });
    ul.appendChild(frag);
  }

  async function runGlobalSearch(rawQuery) {
    const query = String(rawQuery || '').trim();
    state.lastGlobalQuery = query;
    const token = ++state.globalSearchToken;
    const resultsEl = $('global-search-results');
    const statusEl = $('global-search-status');
    resultsEl.textContent = '';
    resultsEl.hidden = true;
    $('global-search-clear').hidden = !query;

    if (!query) {
      panelMessage(statusEl, '在整个书库中搜索正文内容。');
      return;
    }
    panelMessage(statusEl, '正在检索「' + query + '」…', { loading: true });
    try {
      const data = await api('api/search?q=' + encodeURIComponent(query));
      if (token !== state.globalSearchToken) return;
      const results = data && Array.isArray(data.results) ? data.results : [];
      if (!results.length) {
        panelMessage(statusEl, '没有找到包含「' + query + '」的内容。');
        return;
      }
      panelMessage(statusEl, '找到 ' + results.length + ' 条结果，点击可跳转阅读。');
      renderGlobalSearchResults(results, query);
      resultsEl.hidden = false;
    } catch (err) {
      if (token !== state.globalSearchToken) return;
      panelMessage(statusEl, '检索失败：' + ((err && err.message) || '未知错误'), {
        error: true,
        onRetry: function () { runGlobalSearch(query); },
      });
    }
  }

  /* ------------------------------------------------------------------ *
   * event wiring
   * ------------------------------------------------------------------ */

  function bindEvents() {
    /* library header actions */
    $('upload-btn').addEventListener('click', function () {
      if (!state.uploading && !state.scanning) $('file-input').click();
    });
    $('empty-upload-btn').addEventListener('click', function () {
      if (!state.uploading && !state.scanning) $('file-input').click();
    });
    $('file-input').addEventListener('change', function (e) {
      const files = e.target.files;
      if (files && files.length) uploadFiles(files);
      e.target.value = '';
    });
    $('scan-btn').addEventListener('click', scanLibrary);
    $('empty-scan-btn').addEventListener('click', scanLibrary);
    $('library-retry-btn').addEventListener('click', function () { loadLibrary({}); });
    $('global-search-btn').addEventListener('click', function () { openLayer('global-search'); });

    /* library filter */
    $('library-search').addEventListener('input', function (e) {
      state.libraryFilter = e.target.value || '';
      $('library-search-clear').hidden = !state.libraryFilter;
      if (state.libraryLoaded) renderLibrary();
    });
    $('library-search').addEventListener('keydown', function (e) {
      if (e.key === 'Escape' && state.libraryFilter) {
        e.stopPropagation();
        clearLibraryFilter();
      }
    });
    $('library-search-clear').addEventListener('click', clearLibraryFilter);
    $('nomatch-clear-btn').addEventListener('click', clearLibraryFilter);

    /* book cards (open / delete) */
    $('library-grid').addEventListener('click', function (e) {
      if (!(e.target instanceof Element)) return;
      const del = e.target.closest('.book-delete');
      if (del) {
        e.preventDefault();
        requestDeleteBook(del.getAttribute('data-book-id'));
        return;
      }
      const open = e.target.closest('.book-open');
      if (open) openBook(open.getAttribute('data-book-id'));
    });

    /* reader toolbar */
    $('reader-back').addEventListener('click', handleReaderBack);
    $('toc-btn').addEventListener('click', function () { openLayer('toc'); });
    $('reader-search-btn').addEventListener('click', function () { openLayer('book-search'); });
    $('settings-btn').addEventListener('click', function () { openLayer('settings'); });
    $('reader-retry-btn').addEventListener('click', retryReader);

    /* chapter navigation */
    $('prev-btn').addEventListener('click', function () {
      const ch = $('prev-btn').getAttribute('data-chapter');
      if (ch !== null && ch !== '') loadChapter(Number(ch), { restoreScroll: 0 });
    });
    $('next-btn').addEventListener('click', function () {
      const ch = $('next-btn').getAttribute('data-chapter');
      if (ch !== null && ch !== '') loadChapter(Number(ch), { restoreScroll: 0 });
    });

    /* TOC selection */
    $('toc-list').addEventListener('click', function (e) {
      if (!(e.target instanceof Element)) return;
      const btn = e.target.closest('.toc-item');
      if (!btn) return;
      const ch = Number(btn.getAttribute('data-chapter'));
      if (!Number.isFinite(ch)) return;
      closeLayer('toc');
      loadChapter(ch, { restoreScroll: 0 });
    });

    /* in-book search form */
    $('book-search-form').addEventListener('submit', function (e) {
      e.preventDefault();
      runBookSearch($('book-search-input').value);
    });
    $('book-search-input').addEventListener('input', function () {
      $('book-search-clear').hidden = !$('book-search-input').value;
    });
    $('book-search-clear').addEventListener('click', function () {
      $('book-search-input').value = '';
      $('book-search-clear').hidden = true;
      state.bookSearchToken++;
      state.lastBookQuery = '';
      $('book-search-results').textContent = '';
      $('book-search-results').hidden = true;
      panelMessage($('book-search-status'), '输入关键词，搜索本书全文。');
      try { $('book-search-input').focus(); } catch (_) {}
    });
    $('book-search-results').addEventListener('click', function (e) {
      if (!(e.target instanceof Element)) return;
      const btn = e.target.closest('.result-item');
      if (!btn) return;
      const ch = Number(btn.getAttribute('data-chapter'));
      if (!Number.isFinite(ch)) return;
      const query = state.lastBookQuery;
      closeLayer('book-search');
      loadChapter(ch, { restoreScroll: 0, query: query });
    });

    /* global search form */
    $('global-search-form').addEventListener('submit', function (e) {
      e.preventDefault();
      runGlobalSearch($('global-search-input').value);
    });
    $('global-search-input').addEventListener('input', function () {
      $('global-search-clear').hidden = !$('global-search-input').value;
    });
    $('global-search-clear').addEventListener('click', function () {
      $('global-search-input').value = '';
      $('global-search-clear').hidden = true;
      state.globalSearchToken++;
      state.lastGlobalQuery = '';
      $('global-search-results').textContent = '';
      $('global-search-results').hidden = true;
      panelMessage($('global-search-status'), '在整个书库中搜索正文内容。');
      try { $('global-search-input').focus(); } catch (_) {}
    });
    $('global-search-results').addEventListener('click', function (e) {
      if (!(e.target instanceof Element)) return;
      const btn = e.target.closest('.result-item');
      if (!btn) return;
      const bookId = btn.getAttribute('data-book-id');
      const ch = Number(btn.getAttribute('data-chapter'));
      if (!bookId || !Number.isFinite(ch)) return;
      const query = state.lastGlobalQuery;
      closeLayer('global-search');
      openBook(bookId, { chapter: ch, query: query, push: true });
    });

    /* settings */
    Array.prototype.forEach.call(document.querySelectorAll('[data-theme-value]'), function (btn) {
      btn.addEventListener('click', function () {
        updateSettings({ theme: btn.getAttribute('data-theme-value') });
      });
    });
    Array.prototype.forEach.call(document.querySelectorAll('[data-font-value]'), function (btn) {
      btn.addEventListener('click', function () {
        updateSettings({ font: btn.getAttribute('data-font-value') });
      });
    });
    $('size-range').addEventListener('input', function (e) {
      updateSettings({ size: toNumber(e.target.value, 19) });
    });
    $('line-range').addEventListener('input', function (e) {
      updateSettings({ line: toNumber(e.target.value, 1.5) });
    });
    $('size-minus').addEventListener('click', function () {
      updateSettings({ size: clamp(state.settings.size - 1, 13, 40) });
    });
    $('size-plus').addEventListener('click', function () {
      updateSettings({ size: clamp(state.settings.size + 1, 13, 40) });
    });
    $('line-minus').addEventListener('click', function () {
      updateSettings({ line: clamp(round1(state.settings.line - 0.1), 1.2, 3) });
    });
    $('line-plus').addEventListener('click', function () {
      updateSettings({ line: clamp(round1(state.settings.line + 0.1), 1.2, 3) });
    });

    /* confirm dialog */
    $('confirm-ok').addEventListener('click', function () { resolveConfirm(true); });
    $('confirm-cancel').addEventListener('click', function () { resolveConfirm(false); });

    /* backdrop / explicit close buttons */
    document.addEventListener('click', function (e) {
      if (!(e.target instanceof Element)) return;
      const closer = e.target.closest('[data-close]');
      if (!closer) return;
      const name = closer.getAttribute('data-close');
      if (name === 'confirm') resolveConfirm(false);
      else closeLayer(name);
    });

    /* chapter links: keep in-page footnotes local, open external links in a new tab */
    $('chapter-body').addEventListener('click', function (e) {
      if (!(e.target instanceof Element)) return;
      const anchor = e.target.closest('a');
      if (!anchor) return;
      const href = anchor.getAttribute('href') || '';
      if (!href) {
        e.preventDefault();
        return;
      }
      if (href.charAt(0) === '#') {
        e.preventDefault();
        let id = href.slice(1);
        try { id = decodeURIComponent(id); } catch (_) {}
        if (!id) return;
        let target = document.getElementById(id);
        if (!target) {
          const named = Array.prototype.slice.call($('chapter-body').querySelectorAll('a[name]')).filter(function (a) { return a.getAttribute('name') === id; })[0];
          target = named || null;
        }
        if (target && target.scrollIntoView) {
          try { target.scrollIntoView({ block: 'start' }); } catch (_) { target.scrollIntoView(); }
        }
        return;
      }
      e.preventDefault();
      let url = null;
      try { url = new URL(href, document.baseURI); } catch (_) { url = null; }
      if (url && (url.protocol === 'http:' || url.protocol === 'https:')) {
        try { window.open(url.href, '_blank', 'noopener'); } catch (_) {}
      }
    });

    /* scroll / persistence */
    window.addEventListener('scroll', handleReaderScroll, { passive: true });
    window.addEventListener('pagehide', function () { flushActiveProgress(true); });
    document.addEventListener('visibilitychange', function () {
      if (document.visibilityState === 'hidden') flushActiveProgress(true);
    });

    /* restore-scroll cancellation */
    window.addEventListener('wheel', cancelRestore, { passive: true });
    window.addEventListener('touchstart', cancelRestore, { passive: true });
    window.addEventListener('keydown', cancelRestore);

    /* drag & drop onto the library */
    window.addEventListener('dragenter', function (e) {
      if (!hasDraggedFiles(e) || state.view !== 'library') return;
      e.preventDefault();
      dragDepth++;
      $('drop-overlay').hidden = false;
    });
    window.addEventListener('dragover', function (e) {
      if (!hasDraggedFiles(e)) return;
      e.preventDefault();
      if (e.dataTransfer) e.dataTransfer.dropEffect = state.view === 'library' ? 'copy' : 'none';
    });
    window.addEventListener('dragleave', function (e) {
      if (state.view !== 'library' || $('drop-overlay').hidden) return;
      dragDepth = Math.max(0, dragDepth - 1);
      if (dragDepth === 0) $('drop-overlay').hidden = true;
    });
    window.addEventListener('drop', function (e) {
      if (!hasDraggedFiles(e)) return;
      e.preventDefault();
      resetDrop();
      if (state.view === 'library') uploadFiles(e.dataTransfer.files);
      else toast('请回到书库后再导入 EPUB 文件', 'info');
    });
    window.addEventListener('dragend', resetDrop);

    /* keyboard: Escape closes overlays, arrows turn chapters */
    document.addEventListener('keydown', function (e) {
      const confirmLayer = $('confirm-layer');
      if (confirmLayer && !confirmLayer.hidden) {
        if (e.key === 'Escape') {
          e.preventDefault();
          resolveConfirm(false);
        } else if (e.key === 'Tab') {
          trapFocusIn(confirmLayer.querySelector('.modal'), e);
        }
        return;
      }
      if (e.key === 'Escape') {
        if (state.openLayerName) {
          e.preventDefault();
          closeActiveLayer(true);
        }
        return;
      }
      if (state.openLayerName) {
        if (e.key === 'Tab') {
          trapFocusIn($(LAYER_IDS[state.openLayerName]), e);
        }
        return;
      }
      if (state.view !== 'reader' || e.altKey || e.ctrlKey || e.metaKey) return;
      if (isTextEntryTarget(e.target)) return;
      if (e.key === 'ArrowLeft') {
        e.preventDefault();
        goPrevNext(-1);
      } else if (e.key === 'ArrowRight') {
        e.preventDefault();
        goPrevNext(1);
      }
    });

    /* browser back / forward */
    window.addEventListener('popstate', function (e) {
      const s = e.state;
      if (s && s.view === 'reader' && s.bookId) openBook(String(s.bookId), { push: false });
      else showLibrary();
    });
  }

  function isTextEntryTarget(target) {
    if (!(target instanceof Element)) return false;
    if (target.isContentEditable) return true;
    const tag = target.tagName;
    return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT';
  }

  /* ------------------------------------------------------------------ *
   * boot
   * ------------------------------------------------------------------ */

  function boot() {
    bindEvents();
    applySettings();
    if ('scrollRestoration' in history) {
      try { history.scrollRestoration = 'manual'; } catch (_) {}
    }
    loadSettings();
    loadLibrary({});

    const s = history.state;
    const hashBook = hashBookId();
    if (s && s.view === 'reader' && s.bookId) openBook(String(s.bookId), { push: false });
    else if (hashBook) openBook(hashBook, { push: false });
  }

  boot();
})();
