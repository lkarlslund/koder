(function () {
  const {escapeHTML, sanitizeHTML, sanitizeMermaidSVG, highlightMarkdownCode, renderMermaidPlaceholders, renderMermaidDiagrams, rewriteImageSources} = window.KoderMarkdownRuntime;

  function formatBytes(bytes) {
    const value = Number(bytes) || 0;
    if (value < 1024) return value + ' B';
    if (value < 1024 * 1024) return (value / 1024).toFixed(value < 10 * 1024 ? 1 : 0) + ' KB';
    return (value / (1024 * 1024)).toFixed(1) + ' MB';
  }

  function readFileBrowserPreference(name, fallback) {
    try { return localStorage.getItem('koder.' + name) ?? fallback; } catch (_) { return fallback; }
  }

  function writeFileBrowserPreference(name, value) {
    try { localStorage.setItem('koder.' + name, String(value)); } catch (_) {}
  }

  function isExternalResourceURL(value) {
    const src = String(value || '').trim();
    return !src || src.startsWith('#') || src.startsWith('//') || /^[a-z][a-z0-9+.-]*:/i.test(src);
  }

  function resolveMarkdownAssetPath(src, basePath) {
    src = String(src || '').trim();
    if (isExternalResourceURL(src)) return '';
    const cleanSrc = src.split('#')[0].split('?')[0].replace(/\\/g, '/');
    if (!cleanSrc) return '';
    if (cleanSrc.startsWith('/')) return cleanSrc.replace(/^\/+/, '');
    const base = String(basePath || '').replace(/\\/g, '/');
    const baseDir = base.includes('/') ? base.slice(0, base.lastIndexOf('/')) : '';
    const parts = (baseDir ? baseDir + '/' + cleanSrc : cleanSrc).split('/');
    const stack = [];
    for (const part of parts) {
      if (!part || part === '.') continue;
      if (part === '..') {
        if (!stack.length) return '';
        stack.pop();
        continue;
      }
      stack.push(part);
    }
    return stack.join('/');
  }

  function rewriteMarkdownImageSources(html, context) {
    return rewriteImageSources(html, context, img => img.classList.add('file-browser-markdown-image'));
  }

  // Obsidian notes extend Markdown: YAML properties, [[wikilinks]] and
  // ![[embeds]] resolved by name (the server sends the map), callouts,
  // ==highlights==, %%comments%% and #tags. These render the note the way
  // Obsidian shows it; plain Markdown passes through unchanged.
  const obsidianImagePattern = /\.(png|jpe?g|gif|webp|svg|bmp|avif)$/i;

  function splitFrontmatter(text) {
    const match = /^---\r?\n([\s\S]*?)\r?\n(?:---|\.\.\.)\r?\n?/.exec(text);
    if (!match) return {properties: null, body: text};
    return {properties: parseFrontmatter(match[1]), body: text.slice(match[0].length)};
  }

  // parseFrontmatter reads the flat YAML Obsidian writes: key: value, inline
  // [a, b] lists and "- item" lists. Anything deeper is shown as written.
  function parseFrontmatter(yaml) {
    const properties = [];
    let current = null;
    for (const line of String(yaml).split(/\r?\n/)) {
      const item = /^\s+-\s+(.*)$/.exec(line) || (current && /^-\s+(.*)$/.exec(line));
      if (item && current) {
        if (!Array.isArray(current.value)) current.value = current.value ? [current.value] : [];
        current.value.push(unquoteYAML(item[1]));
        continue;
      }
      const pair = /^([^:#\s][^:]*):\s*(.*)$/.exec(line);
      if (pair) {
        let value = pair[2].trim();
        const list = /^\[(.*)\]$/.exec(value);
        current = {key: pair[1].trim(), value: list ? list[1].split(',').map(v => unquoteYAML(v)).filter(Boolean) : unquoteYAML(value)};
        properties.push(current);
      } else if (current && line.trim()) {
        current.value = [].concat(current.value || [], line.trim()).join(' ');
      }
    }
    return properties;
  }

  function unquoteYAML(value) {
    const text = String(value || '').trim();
    const quoted = /^(['"])(.*)\1$/.exec(text);
    return quoted ? quoted[2] : text;
  }

  function propertiesHTML(properties) {
    if (!properties || !properties.length) return '';
    const rows = properties.map(({key, value}) => {
      const values = Array.isArray(value) ? value : [value];
      const cell = values.filter(v => v !== '').map(v => Array.isArray(value)
        ? '<span class="obsidian-property-chip">' + escapeHTML(v) + '</span>'
        : escapeHTML(v)).join(' ');
      return '<tr><th>' + escapeHTML(key) + '</th><td>' + cell + '</td></tr>';
    }).join('');
    return '<table class="obsidian-properties"><tbody>' + rows + '</tbody></table>\n\n';
  }

  // withoutCode applies transform to the text outside fenced and inline code.
  function withoutCode(text, transform) {
    const kept = [];
    const keep = match => '' + (kept.push(match) - 1) + '';
    // A fence runs to its closing fence, or to the end of the note.
    let masked = text.replace(/^([ \t]*)(```|~~~)[^\n]*\n[\s\S]*?(?:\n[ \t]*\2[^\n]*|(?![\s\S]))/gm, keep);
    masked = masked.replace(/(`+)[^`\n][\s\S]*?\1/g, keep);
    return transform(masked).replace(/(\d+)/g, (_, i) => kept[Number(i)]);
  }

  function wikilinkHTML(target, heading, label, resolved, embed) {
    const text = label || (target ? target + (heading ? ' › ' + heading : '') : heading);
    if (!target) {
      return '<a href="#" class="wikilink" data-wikilink-heading="' + escapeHTML(heading) + '">' + escapeHTML(text) + '</a>';
    }
    if (!resolved) {
      return '<a href="#" class="wikilink wikilink-missing" title="' + escapeHTML('No file named ' + target + ' in this vault') + '">' + escapeHTML(text) + '</a>';
    }
    if (embed && obsidianImagePattern.test(resolved)) {
      const width = /^\d+(x\d+)?$/.test(label || '') ? ' width="' + escapeHTML(label.split('x')[0]) + '"' : '';
      return '<img src="/' + escapeHTML(resolved) + '" alt="' + escapeHTML(target) + '"' + width + '>';
    }
    const icon = embed ? '<i class="bi bi-box-arrow-in-down-right"></i> ' : '';
    return '<a href="#" class="wikilink' + (embed ? ' wikilink-embed' : '') + '" data-wikilink-path="' + escapeHTML(resolved) + '"' +
      (heading ? ' data-wikilink-heading="' + escapeHTML(heading) + '"' : '') + ' title="' + escapeHTML(resolved) + '">' + icon + escapeHTML(text) + '</a>';
  }

  // obsidianMarkdown prepares a note for marked. Frontmatter shows as
  // properties for any Markdown; the rest of Obsidian's syntax applies only
  // to notes the server found in a vault (obsidian set).
  function obsidianMarkdown(text, wikilinks, obsidian) {
    const {properties, body} = splitFrontmatter(String(text || ''));
    if (!obsidian) return propertiesHTML(properties) + body;
    const links = wikilinks || {};
    const converted = withoutCode(body, part => part
      .replace(/%%[\s\S]*?%%/g, '')
      .replace(/(!?)\[\[([^\]\n]*)\]\]/g, (_, bang, inner) => {
        const [ref, ...labelParts] = inner.split('|');
        const label = labelParts.join('|').trim();
        const hashAt = ref.search(/[#^]/);
        const target = (hashAt >= 0 ? ref.slice(0, hashAt) : ref).trim();
        const heading = hashAt >= 0 ? ref.slice(hashAt + 1).replace(/^[#^]+/, '').trim() : '';
        return wikilinkHTML(target, heading, label, links[target], bang === '!');
      })
      .replace(/==(?=\S)([^=\n]+?)==/g, '<mark>$1</mark>')
      .replace(/(^|\s)#([\p{L}_][\p{L}\p{N}_/-]*)/gu, '$1<span class="obsidian-tag">#$2</span>'));
    return propertiesHTML(properties) + converted;
  }

  // renderObsidianCallouts turns > [!type] Title blockquotes into callouts;
  // [!type]- and [!type]+ fold, closed and open.
  function renderObsidianCallouts(html) {
    const template = document.createElement('template');
    template.innerHTML = html;
    template.content.querySelectorAll('blockquote').forEach(quote => {
      const first = quote.firstElementChild;
      if (!first || first.tagName !== 'P') return;
      // The title line ends in a newline, or in <br> when line breaks are kept.
      const match = /^\s*\[!([\w-]+)\]([+-]?)[ \t]*([^\n]*?)(?:\s*<br\s*\/?>\n?|\n|$)/.exec(first.innerHTML);
      if (!match) return;
      const type = match[1].toLowerCase();
      const title = match[3].trim() || type.charAt(0).toUpperCase() + type.slice(1);
      first.innerHTML = first.innerHTML.slice(match[0].length);
      if (!first.innerHTML.trim()) first.remove();
      const callout = document.createElement(match[2] ? 'details' : 'div');
      callout.className = 'obsidian-callout';
      callout.dataset.callout = type;
      if (match[2] === '+') callout.open = true;
      const head = document.createElement(match[2] ? 'summary' : 'div');
      head.className = 'obsidian-callout-title';
      head.innerHTML = title;
      const content = document.createElement('div');
      content.className = 'obsidian-callout-content';
      content.append(...quote.childNodes);
      callout.append(head, content);
      quote.replaceWith(callout);
    });
    return template.innerHTML;
  }

  function configureMermaid() {
    if (!window.mermaid || window.koderFilesMermaidConfigured) return;
    mermaid.initialize({
      startOnLoad: false,
      securityLevel: 'strict',
      theme: 'dark',
      flowchart: {htmlLabels: true, curve: 'basis', useMaxWidth: true}
    });
    window.koderFilesMermaidConfigured = true;
  }

  function errorDetails(err) {
    if (!err) return 'Unknown error';
    if (typeof err === 'string') return err;
    const message = String(err.message || err.str || err.name || err);
    const hash = String(err.hash?.text || err.hash?.token || '').trim();
    return hash ? message + '\nNear: ' + hash : message;
  }

  const followModes = ['off', 'file', 'files'];

  // remember keeps a bounded map, dropping the entry used least recently.
  function remember(map, key, value) {
    map.delete(key);
    map.set(key, value);
    if (map.size > 50) map.delete(map.keys().next().value);
  }

  function compareEntries(a, b) {
    if (!!a.dir !== !!b.dir) return a.dir ? -1 : 1;
    const x = String(a.name || '').toLowerCase();
    const y = String(b.name || '').toLowerCase();
    return x < y ? -1 : x > y ? 1 : 0;
  }

  window.koderFilesApp = function () {
    // File text as it was when change tracking started (baselines), and as
    // the page last showed it (shown). They live outside Alpine's state,
    // since large strings need no reactivity; changeEpoch marks updates.
    const baselines = new Map();
    const shown = new Map();
    let latestFrom = null; // {path, content}: the version before the latest edit
    const pendingRPC = new Map();
    let rpcSeq = 0;
    const previewCache = {};
    // The PDF viewer lives outside Alpine's reactive state: PDF.js objects
    // use private fields, which a reactive proxy breaks.
    let pdfViewer = null;
    let pdfKey = '';
    return {
      sessionID: '',
      chatID: '',
      projectRoot: '',
      treeLoading: false,
      treeError: '',
      selectedPath: '',
      // On a phone the tree and the open file take turns on screen; this
      // shows the tree while a file is open.
      phoneTree: false,
      selectedNode: null,
      currentDir: '',
      mutationBusy: false,
      mutationStatus: '',
      mutationError: '',
      fileRequest: 0,
      dropTarget: null,
      dragPath: null,
      fileDialog: null,
      file: null,
      fileLoading: false,
      fileError: '',
      sendStatus: '',
      sendStatusKind: 'secondary',
      sendBusy: false,
      viewMode: 'preview',
      treeRatio: Number(readFileBrowserPreference('fileTreeRatio', '0.26')),
      resizingTree: false,
      childrenByPath: {},
      expanded: {},
      watchSocket: null,
      watchRetry: 0,
      watchConnected: false,
      watchSentKey: null,
      watchedPaths: [],
      followMode: followModes.includes(readFileBrowserPreference('fileFollowMode', 'off')) ? readFileBrowserPreference('fileFollowMode', 'off') : 'off',
      showChanges: readFileBrowserPreference('fileShowChanges', 'true') !== 'false',
      treeMarks: {},
      removedEntries: {},
      changeEpoch: 0,
      pdf: {loading: false, error: '', pages: 0, page: 0, zoom: 1},
      imageLightbox: {open: false, kind: 'svg', src: '', html: '', title: '', meta: '', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1},

      init() {
        const match = location.pathname.match(/^\/s\/([^/]+)\/files$/);
        this.sessionID = match ? decodeURIComponent(match[1]) : '';
        this.chatID = String(new URLSearchParams(location.search).get('chat') || '').trim();
        configureMermaid();
        this.loadTree('').then(() => {
          const path = this.pathFromURL();
          if (path) this.openPathFromURL(path);
        });
        this.connectWatch();
        window.addEventListener('popstate', () => {
          const path = this.pathFromURL();
          if (path) {
            this.openPathFromURL(path, {replaceURL: true});
          } else {
            this.fileRequest++;
            this.selectedPath = '';
            this.selectedNode = null;
            this.currentDir = '';
            this.closePDF();
            this.file = null;
            this.fileError = '';
            this.fileLoading = false;
          }
        });
        document.addEventListener('click', event => this.handleMarkdownLinkClick(event) || this.handleMediaPreviewClick(event));
        // Dropping a local file outside a target must not navigate away.
        window.addEventListener('dragover', event => {
          if (Array.from(event.dataTransfer?.types || []).includes('Files')) event.preventDefault();
        });
        window.addEventListener('drop', event => {
          if (Array.from(event.dataTransfer?.types || []).includes('Files')) event.preventDefault();
          this.dropTarget = null;
        });
        this.clampTreeRatio();
      },

      fileBrowserLayoutStyle() {
        const width = window.innerWidth || 1440;
        const treeWidth = Math.round(Math.max(240, Math.min(720, width * this.treeRatio)));
        return '--file-tree-width: ' + treeWidth + 'px;';
      },

      clampTreeRatio() {
        if (!Number.isFinite(this.treeRatio)) this.treeRatio = 0.26;
        this.treeRatio = Math.max(0.15, Math.min(0.55, this.treeRatio));
      },

      startTreeResize(event) {
        if ((window.innerWidth || 0) <= 760) return;
        event.preventDefault();
        this.resizingTree = true;
        const layout = event.currentTarget?.parentElement;
        const move = pointerEvent => {
          const rect = layout?.getBoundingClientRect();
          if (!rect || rect.width <= 0) return;
          this.treeRatio = Math.max(0.15, Math.min(0.55, (pointerEvent.clientX - rect.left) / rect.width));
        };
        const stop = () => {
          this.resizingTree = false;
          this.clampTreeRatio();
          writeFileBrowserPreference('fileTreeRatio', this.treeRatio.toFixed(4));
          window.removeEventListener('pointermove', move);
          window.removeEventListener('pointerup', stop);
          window.removeEventListener('pointercancel', stop);
        };
        window.addEventListener('pointermove', move);
        window.addEventListener('pointerup', stop);
        window.addEventListener('pointercancel', stop);
        move(event);
      },

      sessionURL() {
        if (!this.sessionID) return '/';
        const base = '/s/' + encodeURIComponent(this.sessionID);
        return this.chatID ? base + '/c/' + encodeURIComponent(this.chatID) : base;
      },

      filesURL(path) {
        const base = this.sessionID ? '/s/' + encodeURIComponent(this.sessionID) + '/files' : '/files';
        const value = String(path || '').trim();
        const params = new URLSearchParams();
        if (this.chatID) params.set('chat', this.chatID);
        if (value) params.set('path', value);
        const query = params.toString();
        return query ? base + '?' + query : base;
      },

      fileAPIURL(action, path) {
        const params = new URLSearchParams();
        if (path !== undefined) params.set('path', String(path || ''));
        if (this.chatID) params.set('chat', this.chatID);
        const query = params.toString();
        return '/api/sessions/' + encodeURIComponent(this.sessionID) + '/files/' + action + (query ? '?' + query : '');
      },
      rawFileURL(path) {
        return this.fileAPIURL('raw', String(path || '').replace(/^\/+/, ''));
      },

      openFileURL(path) {
        return this.downloadFileURL(path) + '&inline=1';
      },
      downloadFileURL(path) {
        return this.fileAPIURL('download', String(path || '').replace(/^\/+/, ''));
      },

      pathFromURL() {
        return String(new URLSearchParams(location.search).get('path') || '').trim();
      },

      setFileURL(path, options = {}) {
        const target = this.filesURL(path);
        if (location.pathname + location.search === target) return;
        if (options.replaceURL) history.replaceState(null, '', target);
        else history.pushState(null, '', target);
      },
      selectedText() {
        const text = String(window.getSelection?.().toString() || '').trim();
        return text.length > 0 ? text : '';
      },

      async sendFileToChat(options = {}) {
        if (!this.file || this.sendBusy) return;
        if (!this.chatID) {
          this.sendStatus = 'Open this file browser from a chat to send file context.';
          this.sendStatusKind = 'danger';
          return;
        }
        const selected = this.selectedText();
        const payload = {
          chat_id: this.chatID,
          path: this.file.path,
          text: options.selection ? selected : '',
          include_content: !!options.content,
          steer: !!options.steer
        };
        if (options.selection && !payload.text) {
          this.sendStatus = 'Select text in the file preview first.';
          this.sendStatusKind = 'danger';
          return;
        }
        this.sendBusy = true;
        this.sendStatus = '';
        this.sendStatusKind = 'secondary';
        try {
          const resp = await fetch(this.fileAPIURL('send'), {
            method: 'POST',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify(payload)
          });
          if (!resp.ok) throw new Error(await resp.text());
          this.sendStatus = 'Queued in chat';
          this.sendStatusKind = 'success';
        } catch (err) {
          this.sendStatus = String(err.message || err || 'Send failed').trim();
          this.sendStatusKind = 'danger';
        } finally {
          this.sendBusy = false;
        }
      },

      nodeIndent(depth) {
        return {'padding-left': (0.55 + Number(depth || 0) * 1.05) + 'rem'};
      },

      nodeIcon(node) {
        if (!node.dir) return 'bi-file-earmark-text';
        return this.expanded[node.path || ''] ? 'bi-folder2-open' : 'bi-folder';
      },

      // The page keeps the open folders and the open file current by watching
      // them over the websocket. After a reconnect it reloads everything,
      // since changes made while it was away were not reported.
      connectWatch() {
        if (!this.sessionID || !window.WebSocket) return;
        const socket = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws');
        this.watchSocket = socket;
        socket.addEventListener('open', () => {
          if (this.watchSocket !== socket) return;
          const reconnected = this.watchConnected;
          this.watchConnected = true;
          this.watchRetry = 0;
          this.watchSentKey = null;
          if (reconnected) this.applyFilesChanged({session_id: this.sessionID, dirs: this.watchedDirs(), paths: this.file?.path ? [this.file.path] : []});
          else this.syncWatch();
        });
        socket.addEventListener('message', event => {
          let message = null;
          try { message = JSON.parse(event.data); } catch (_) { return; }
          if (message?.type === 'files_changed') this.applyFilesChanged(message.payload || {});
          else if (message && pendingRPC.has(message.id)) {
            pendingRPC.get(message.id)(message);
            pendingRPC.delete(message.id);
          }
        });
        socket.addEventListener('close', () => {
          if (this.watchSocket !== socket) return;
          this.watchSocket = null;
          for (const resolve of pendingRPC.values()) resolve(null);
          pendingRPC.clear();
          const delay = Math.min(30000, 1000 * 2 ** this.watchRetry++);
          setTimeout(() => this.connectWatch(), delay);
        });
      },

      // watchedDirs lists the folders whose entries the tree shows.
      watchedDirs() {
        const dirs = [];
        const walk = parent => {
          if (!this.childrenByPath[parent]) return;
          dirs.push(parent);
          for (const child of this.childrenByPath[parent]) {
            if (child.dir && this.expanded[child.path || '']) walk(child.path || '');
          }
        };
        walk('');
        // Keep the open file current even when its folder is collapsed.
        const fileDir = this.file?.path ? this.parentPath(this.file.path) : null;
        if (fileDir !== null && !dirs.includes(fileDir)) dirs.push(fileDir);
        return dirs.slice(0, 256);
      },

      syncWatch() {
        const socket = this.watchSocket;
        if (!socket || socket.readyState !== WebSocket.OPEN) return;
        const paths = this.watchedDirs();
        const key = JSON.stringify(paths);
        if (key === this.watchSentKey) return;
        this.watchSentKey = key;
        this.watchRPC('watch_files', {session_id: this.sessionID, chat_id: this.chatID, paths}).then(reply => {
          if (reply?.ok) this.watchedPaths = reply.result?.paths || [];
          else if (reply) console.warn('watch_files:', reply.error);
        });
      },

      // watchRPC sends a request over the watch connection and resolves with
      // the reply, or with null when the connection is not open.
      watchRPC(method, params) {
        const socket = this.watchSocket;
        if (!socket || socket.readyState !== WebSocket.OPEN) return Promise.resolve(null);
        const id = 'files-' + (++rpcSeq);
        return new Promise(resolve => {
          pendingRPC.set(id, resolve);
          socket.send(JSON.stringify({id, method, params}));
        });
      },

      setFollowMode(mode) {
        this.followMode = followModes.includes(mode) ? mode : 'off';
        writeFileBrowserPreference('fileFollowMode', this.followMode);
      },

      toggleChanges() {
        this.showChanges = !this.showChanges;
        writeFileBrowserPreference('fileShowChanges', this.showChanges);
      },

      hasChanges() {
        void this.changeEpoch;
        if (Object.keys(this.treeMarks).length) return true;
        const path = this.file?.path;
        return !!path && baselines.has(path) && baselines.get(path) !== this.file.content;
      },

      // clearChanges drops every change mark and tracks changes from now.
      async clearChanges() {
        this.treeMarks = {};
        this.removedEntries = {};
        baselines.clear();
        latestFrom = null;
        if (this.file?.path && typeof this.file.content === 'string') baselines.set(this.file.path, this.file.content);
        this.changeEpoch++;
        await this.watchRPC('reset_file_baselines', {});
      },

      // ensureBaseline fetches the version a file's marks compare against:
      // the server's copy from when its folder was first watched, or, when
      // the server has none, the version the page first showed.
      async ensureBaseline(path, content) {
        if (baselines.has(path)) return;
        const reply = await this.watchRPC('file_baseline', {session_id: this.sessionID, path});
        if (baselines.has(path)) return;
        // A file created since watching started has no earlier text; marking
        // all of it as inserted says nothing the tree does not already say.
        remember(baselines, path, reply?.ok && reply.result?.known && reply.result.existed ? reply.result.content : content);
        this.changeEpoch++;
      },

      noteTreeChanges(dir, before, after) {
        const old = new Map(before.map(entry => [entry.path, entry]));
        const now = new Set(after.map(entry => entry.path));
        let ghosts = this.removedEntries[dir] || [];
        for (const entry of after) {
          const previous = old.get(entry.path);
          if (!previous) {
            this.treeMarks[entry.path] = this.treeMarks[entry.path] === 'removed' ? 'modified' : 'added';
            ghosts = ghosts.filter(ghost => ghost.path !== entry.path);
          } else if (!entry.dir && (previous.modified !== entry.modified || previous.size !== entry.size) && this.treeMarks[entry.path] !== 'added') {
            this.treeMarks[entry.path] = 'modified';
          }
        }
        for (const entry of before) {
          if (now.has(entry.path)) continue;
          if (this.treeMarks[entry.path] === 'added') {
            delete this.treeMarks[entry.path]; // came and went: nothing to show
          } else {
            this.treeMarks[entry.path] = 'removed';
            ghosts = ghosts.filter(ghost => ghost.path !== entry.path).concat({...entry, ghost: true});
          }
        }
        if (ghosts.length) this.removedEntries[dir] = ghosts;
        else delete this.removedEntries[dir];
      },

      nodeClasses(node) {
        const classes = [];
        if (this.selectedNode?.path === node.path && !node.ghost) classes.push('active');
        if (node.ignored) classes.push('git-ignored');
        if (node.dir && !node.ghost && this.dropTarget === node.path) classes.push('drop-target');
        const mark = this.treeMarks[node.path];
        if (this.showChanges && mark && (mark === 'removed') === !!node.ghost) classes.push('change-' + mark);
        return classes.join(' ');
      },

      listedFile(path) {
        return (this.childrenByPath[this.parentPath(path)] || []).some(entry => !entry.dir && entry.path === path);
      },

      scrollToLatestChange() {
        this.$nextTick(() => requestAnimationFrame(() => {
          const target = document.querySelector('.file-browser-main [data-latest-change]');
          if (target) target.scrollIntoView({block: 'center', behavior: 'smooth'});
        }));
      },

      // followFile opens a file that just changed and scrolls to the change.
      async followFile(path) {
        let before = shown.get(path);
        if (before === undefined) {
          const reply = await this.watchRPC('file_baseline', {session_id: this.sessionID, path});
          if (reply?.ok && reply.result?.known) {
            before = reply.result.existed ? reply.result.content : '';
            if (reply.result.existed && !baselines.has(path)) remember(baselines, path, before);
          }
        }
        await this.expandParents(path);
        await this.loadFile(path, {replaceURL: true});
        if (this.file?.path !== path) return;
        latestFrom = before !== undefined && before !== this.file.content ? {path, content: before} : null;
        this.changeEpoch++;
        this.scrollToLatestChange();
      },

      async applyFilesChanged(change) {
        if (change.session_id && change.session_id !== this.sessionID) return;
        const shown = new Set(this.watchedDirs());
        for (const dir of change.dirs || []) {
          if (shown.has(dir)) await this.loadTree(dir, {quiet: true});
        }
        // Forget open folders that were removed or renamed.
        for (const key of Object.keys(this.childrenByPath)) {
          if (key && !(this.childrenByPath[this.parentPath(key)] || []).some(child => child.dir && child.path === key)) {
            delete this.childrenByPath[key];
            delete this.expanded[key];
          }
        }
        // Upload into the nearest folder that still exists.
        while (this.currentDir && !(this.childrenByPath[this.parentPath(this.currentDir)] || []).some(child => child.dir && child.path === this.currentDir)) {
          this.currentDir = this.parentPath(this.currentDir);
        }
        if (this.followMode === 'files') {
          const target = (change.paths || []).slice().reverse().find(path => this.listedFile(path));
          if (target && target !== this.file?.path) await this.followFile(target);
        }
        await this.followOpenFile(change.paths || []);
        // Folders may have been removed and created again, which drops
        // their watch on the server; send the list again.
        this.watchSentKey = null;
        this.syncWatch();
      },

      // followOpenFile reloads the open file when a change names it or when
      // its folder listing disagrees with what is shown, which also covers
      // events missed while its folder was being recreated.
      async followOpenFile(paths) {
        const file = this.file;
        if (!file?.path) return;
        const dir = this.parentPath(file.path);
        const parentListsDir = dir === '' || (this.childrenByPath[this.parentPath(dir)] || []).some(entry => entry.dir && entry.path === dir);
        if (!this.childrenByPath[dir] && parentListsDir) await this.loadTree(dir, {quiet: true});
        const entry = (this.childrenByPath[dir] || []).find(item => !item.dir && item.path === file.path);
        if (paths.includes(file.path) || !entry || this.fileError || entry.modified !== file.modified || entry.size !== file.size) {
          await this.loadFile(file.path, {reload: true});
        }
      },

      visibleNodes() {
        const output = [];
        const append = (parent, depth) => {
          let children = this.childrenByPath[parent] || [];
          if (this.showChanges && this.removedEntries[parent]?.length) children = children.concat(this.removedEntries[parent]).sort(compareEntries);
          children.forEach(child => {
            output.push({...child, depth});
            if (child.dir && !child.ghost && this.expanded[child.path || '']) append(child.path || '', depth + 1);
          });
        };
        append('', 0);
        return output;
      },

      async refresh() {
        const open = Object.keys(this.expanded).filter(key => this.expanded[key]).sort((a, b) => a.split('/').length - b.split('/').length);
        this.childrenByPath = {};
        await this.loadTree('');
        for (const key of open) {
          if (this.visibleNodes().some(node => node.path === key && node.dir)) await this.loadTree(key);
          else delete this.expanded[key];
        }
      },

      parentPath(path) {
        const index = path.lastIndexOf('/');
        return index < 0 ? '' : path.slice(0, index);
      },

      selectRoot() {
        if (this.mutationBusy) return;
        this.currentDir = '';
        this.selectedNode = null;
      },

      beginFileDialog(action) {
        if (this.mutationBusy || (action !== 'mkdir' && !this.selectedNode)) return;
        this.fileDialog = {
          action, path: this.selectedNode?.path || '', dir: !!this.selectedNode?.dir,
          value: action === 'mkdir' ? (this.currentDir ? this.currentDir + '/' : '') : this.selectedNode.path,
          error: ''
        };
        this.$nextTick(() => {
          const input = this.$refs.fileDialogInput;
          if (action !== 'delete' && input) { input.focus(); input.select(); }
          else this.$refs.fileDialogCancel?.focus();
        });
      },

      async submitFileDialog() {
        const dialog = this.fileDialog;
        if (!dialog || this.mutationBusy) return;
        const payload = dialog.action === 'mkdir' ? {path: dialog.value}
          : {path: dialog.path, destination: dialog.value, recursive: dialog.dir};
        if (await this.changeFile(dialog.action, payload)) this.fileDialog = null;
        else dialog.error = this.mutationError;
      },

      async changeFile(action, payload) {
        if (this.mutationBusy) return false;
        this.mutationBusy = true;
        this.mutationError = '';
        this.mutationStatus = '';
        try {
          const response = await fetch(this.fileAPIURL(action), {
            method: 'POST', headers: {'Content-Type': 'application/json', 'X-Koder-File-Action': '1'}, body: JSON.stringify(payload)
          });
          if (!response.ok) throw new Error(await response.text());
          const affects = value => value === payload.path || value.startsWith(payload.path + '/');
          if (action === 'move' || action === 'delete') {
            for (const key of Object.keys(this.expanded)) if (affects(key)) delete this.expanded[key];
            if (affects(this.currentDir)) this.currentDir = action === 'move' ? payload.destination + this.currentDir.slice(payload.path.length) : this.parentPath(payload.path);
            if (this.selectedNode && affects(this.selectedNode.path)) {
              const next = payload.destination + this.selectedNode.path.slice(payload.path.length);
              this.selectedNode = action === 'move' ? {...this.selectedNode, path: next, name: next.split('/').pop()} : null;
            }
            if (affects(this.selectedPath)) {
              const next = action === 'move' ? payload.destination + this.selectedPath.slice(payload.path.length) : '';
              this.fileRequest++;
              this.selectedPath = next;
              this.file = null;
              this.fileError = '';
              this.fileLoading = false;
              this.setFileURL(next, {replaceURL: true});
            }
          }
          await this.refresh();
          if (action === 'move') await this.expandParents(payload.destination);
          if (this.selectedPath && !this.file) await this.loadFile(this.selectedPath, {replaceURL: true});
          this.mutationStatus = action === 'delete' ? 'Deleted ' + payload.path : action === 'move' ? 'Moved to ' + payload.destination : 'Created ' + payload.path;
          return true;
        } catch (err) {
          this.mutationError = String(err.message || err).trim();
          return false;
        } finally {
          this.mutationBusy = false;
        }
      },

      async uploadFiles(files, directory = this.currentDir) {
        files = Array.from(files || []);
        if (!files.length || this.mutationBusy) return;
        this.mutationBusy = true;
        this.mutationError = '';
        let completed = 0;
        const failures = [];
        try {
          for (const file of files) {
            const path = (directory ? directory + '/' : '') + file.name;
            this.mutationStatus = 'Uploading ' + (completed + failures.length + 1) + '/' + files.length + ': ' + file.name;
            try {
              if (file.size > 256 * 1024 * 1024) throw new Error('maximum size is 256 MB per file');
              const response = await fetch(this.fileAPIURL('upload', path), {
                method: 'POST', headers: {'Content-Type': 'application/octet-stream', 'X-Koder-File-Action': '1'}, body: file
              });
              if (!response.ok) throw new Error(await response.text());
              completed++;
            } catch (err) { failures.push(file.name + ': ' + String(err.message || err).trim()); }
          }
          if (directory) {
            await this.expandParents(directory + '/_');
            this.expanded[directory] = true;
          }
          await this.refresh();
          this.mutationStatus = 'Uploaded ' + completed + '/' + files.length + ' files to ' + (directory || 'project root');
          this.mutationError = failures.join('\n');
        } finally { this.mutationBusy = false; }
      },

      startFileDrag(event, node) {
        if (this.mutationBusy) { event.preventDefault(); return; }
        this.dragPath = node.path;
        event.dataTransfer.effectAllowed = 'move';
        event.dataTransfer.setData('application/x-koder-file', JSON.stringify({session: this.sessionID, path: node.path}));
      },

      fileDragOver(event, directory) {
        const types = Array.from(event.dataTransfer?.types || []);
        if (this.mutationBusy || (!types.includes('Files') && !types.includes('application/x-koder-file'))) return;
        event.preventDefault();
        event.stopPropagation();
        const invalid = this.dragPath !== null && (directory === this.dragPath || directory.startsWith(this.dragPath + '/') || directory === this.parentPath(this.dragPath));
        event.dataTransfer.dropEffect = invalid ? 'none' : types.includes('Files') ? 'copy' : 'move';
        this.dropTarget = invalid ? null : directory;
      },

      async dropFiles(event, directory) {
        event.preventDefault();
        event.stopPropagation();
        this.dropTarget = null;
        if (this.mutationBusy) return;
        const transfer = event.dataTransfer;
        if (Array.from(transfer.types).includes('Files')) {
          if (Array.from(transfer.items || []).some(item => item.webkitGetAsEntry?.()?.isDirectory)) {
            this.mutationError = 'Drop files, not folders. You can create a folder first using New folder.';
            return;
          }
          await this.uploadFiles(transfer.files, directory);
          return;
        }
        try {
          const data = JSON.parse(transfer.getData('application/x-koder-file'));
          if (data.session !== this.sessionID || typeof data.path !== 'string') throw new Error('Move files within the same session.');
          if (directory === this.parentPath(data.path)) return;
          await this.changeFile('move', {path: data.path, destination: (directory ? directory + '/' : '') + data.path.split('/').pop()});
        } catch (err) { this.mutationError = String(err.message || err); }
      },

      async openNode(node) {
        if (!node || node.ghost || this.mutationBusy) return;
        this.selectedNode = node;
        this.currentDir = node.dir ? node.path : this.parentPath(node.path);
        if (node.dir) {
          const key = node.path || '';
          this.expanded[key] = !this.expanded[key];
          // A folder closed earlier was not watched, so reload it.
          if (this.expanded[key]) await this.loadTree(key, {quiet: !!this.childrenByPath[key]});
          this.syncWatch();
          return;
        }
        await this.loadFile(node.path);
      },

      async openPathFromURL(path, options = {}) {
        const clean = String(path || '').replace(/^\/+/, '');
        if (!clean) return;
        await this.expandParents(clean);
        await this.loadFile(clean, {replaceURL: options.replaceURL});
      },

      async expandParents(path) {
        const parts = String(path || '').split('/').filter(Boolean);
        let parent = '';
        for (let i = 0; i < parts.length - 1; i++) {
          parent = parent ? parent + '/' + parts[i] : parts[i];
          this.expanded[parent] = true;
          if (!this.childrenByPath[parent]) await this.loadTree(parent);
        }
      },

      // loadTree with quiet set shows no spinner and, if the folder is
      // gone, drops it from the tree instead of reporting an error.
      async loadTree(path, options = {}) {
        if (!this.sessionID) return;
        if (!options.quiet) {
          this.treeLoading = true;
          this.treeError = '';
        }
        try {
          const response = await fetch(this.fileAPIURL('tree', path || ''), {cache: 'no-store'});
          if (!response.ok) throw new Error(await response.text() || 'tree load failed');
          const data = await response.json();
          this.projectRoot = data.project_root || this.projectRoot;
          const key = data.path || '';
          const entries = Array.isArray(data.entries) ? data.entries : [];
          if (options.quiet && this.childrenByPath[key]) this.noteTreeChanges(key, this.childrenByPath[key], entries);
          this.childrenByPath[key] = entries;
        } catch (err) {
          if (!options.quiet) this.treeError = err.message || String(err);
          else if (path) {
            delete this.childrenByPath[path];
            delete this.expanded[path];
          }
        } finally {
          if (!options.quiet) this.treeLoading = false;
          this.syncWatch();
        }
      },

      // loadFile with reload set refreshes the open file in place: no
      // spinner, and the view mode and scroll position stay.
      async loadFile(path, options = {}) {
        if (!this.sessionID || !path) return;
        if (options.reload) return this.reloadFile(path);
        this.closePDF();
        latestFrom = null;
        const request = ++this.fileRequest;
        this.selectedPath = path;
        this.selectedNode = {path, name: path.split('/').pop(), dir: false};
        this.currentDir = this.parentPath(path);
        this.phoneTree = false;
        this.fileLoading = true;
        this.fileError = '';
        this.file = null;
        this.setFileURL(path, options);
        try {
          const response = await fetch(this.fileAPIURL('read', path), {cache: 'no-store'});
          if (!response.ok) throw new Error(await response.text() || 'file load failed');
          const file = await response.json();
          if (request !== this.fileRequest) return;
          this.file = file;
          this.projectRoot = this.file.project_root || this.projectRoot;
          this.viewMode = this.file.markdown ? 'preview' : 'source';
          if (typeof file.content === 'string') {
            remember(shown, path, file.content);
            this.ensureBaseline(path, file.content);
          }
        } catch (err) {
          if (request === this.fileRequest) this.fileError = err.message || String(err);
        } finally {
          if (request === this.fileRequest) this.fileLoading = false;
          this.syncWatch();
        }
      },

      async reloadFile(path) {
        const request = ++this.fileRequest;
        try {
          const response = await fetch(this.fileAPIURL('read', path), {cache: 'no-store'});
          if (request !== this.fileRequest) return;
          if (response.status === 404) {
            this.fileError = 'This file was deleted or moved.';
            return;
          }
          if (!response.ok) return;
          const file = await response.json();
          if (request !== this.fileRequest) return;
          const before = this.file?.path === path && !this.fileError ? this.file.content : shown.get(path);
          const mode = this.viewMode;
          this.file = file;
          this.fileError = '';
          if (file.markdown) this.viewMode = mode;
          if (typeof file.content !== 'string') return;
          remember(shown, path, file.content);
          if (typeof before === 'string' && before !== file.content) {
            latestFrom = {path, content: before};
            this.changeEpoch++;
            if (this.followMode !== 'off') this.scrollToLatestChange();
          }
        } catch (_) {
          // Keep showing the last version; the next change tries again.
        }
      },

      fileMeta() {
        if (!this.file) return '';
        const parts = [formatBytes(this.file.size)];
        if (this.file.language) parts.push(this.file.language);
        if (this.file.modified) parts.push(new Date(this.file.modified).toLocaleString());
        return parts.join(' · ');
      },

      isImageFile() {
        const mime = String(this.file?.mime || '').toLowerCase();
        return Boolean(this.file?.image || mime.startsWith('image/'));
      },

      isPDFFile() {
        return Boolean(this.file?.pdf);
      },

      // mountPDF shows the open PDF in root. A new version of the same file
      // replaces the old one at the same place and zoom.
      mountPDF(root) {
        const file = this.file;
        if (!file?.pdf || !window.KoderPDFPreview) return;
        const key = [file.path, file.modified, file.size].join('|');
        if (pdfViewer && pdfKey === key) return;
        const keep = pdfViewer && pdfKey.startsWith(file.path + '|') ? {scrollTop: pdfViewer.scrollTop, zoom: pdfViewer.zoom} : {};
        this.closePDF();
        pdfKey = key;
        pdfViewer = window.KoderPDFPreview.mount(root.querySelector('.file-browser-pdf-pages'), root.querySelector('.file-browser-pdf-scroll'), {
          url: this.rawFileURL(file.path) + '&v=' + encodeURIComponent(file.modified || ''),
          onState: state => { this.pdf = state; },
          ...keep,
        });
      },

      closePDF() {
        pdfViewer?.destroy();
        pdfViewer = null;
        pdfKey = '';
      },

      // zoomPDF scales the pages by factor; 0 fits them to the width.
      zoomPDF(factor) {
        if (!pdfViewer) return;
        if (factor === 0) pdfViewer.setZoom(1);
        else pdfViewer.zoomBy(factor);
      },

      pdfStatus() {
        if (this.pdf.loading) return 'Loading PDF';
        if (!this.pdf.pages) return '';
        return 'Page ' + this.pdf.page + ' of ' + this.pdf.pages;
      },

      imagePreviewURL() {
        return this.file?.path ? this.rawFileURL(this.file.path) : '';
      },

      // previewHTML is the rendered Markdown with change marks, and with the
      // latest edit tagged so following can scroll to it.
      previewHTML() {
        const file = this.file;
        void this.changeEpoch;
        const marks = this.showChanges;
        const content = file?.content || '';
        const base = marks ? baselines.get(file.path) : undefined;
        const before = latestFrom?.path === file.path ? latestFrom.content : null;
        const html = this.markdownHTML(content, file.path);
        if ((base === undefined || base === content) && before == null) return html;
        const cache = previewCache;
        if (cache.html === html && cache.base === base && cache.before === before && cache.marks === marks) return cache.out;
        const out = window.KoderFileChanges.decoratePreview(html, {
          baseHTML: base === undefined ? null : this.markdownHTML(base, file.path),
          prevHTML: before == null ? null : this.markdownHTML(before, file.path),
          marks,
        });
        Object.assign(cache, {html, base, before, marks, out});
        return out;
      },

      sourceHTML() {
        const file = this.file;
        void this.changeEpoch;
        const marks = this.showChanges;
        const base = marks ? baselines.get(file.path) : undefined;
        const before = latestFrom?.path === file.path ? latestFrom.content : null;
        return window.KoderFileChanges.decorateSource(file.content || '', this.highlightedContent(), {baseText: base ?? null, prevText: before, marks});
      },

      highlightedContent() {
        const text = this.file?.content || '';
        const language = this.file?.language || '';
        if (!window.hljs) return escapeHTML(text);
        try {
          if (language && hljs.getLanguage(language)) return hljs.highlight(text, {language, ignoreIllegals: true}).value;
          return hljs.highlightAuto(text).value;
        } catch (_) {
          return escapeHTML(text);
        }
      },

      markdownHTML(source, filePath) {
        const text = String(source || '');
        if (!text.trim()) return '';
        if (!window.marked) return '<pre>' + escapeHTML(text) + '</pre>';
        // Obsidian keeps single line breaks unless the vault turns on
        // strict line breaks.
        const obsidian = this.file?.obsidian || null;
        marked.setOptions({gfm: true, breaks: !!obsidian && !obsidian.strict_line_breaks});
        let html = marked.parse(obsidianMarkdown(text, this.file?.wikilinks, obsidian));
        html = renderObsidianCallouts(html);
        html = rewriteMarkdownImageSources(html, {
          basePath: filePath || this.file?.path || '',
          projectRoot: this.projectRoot,
          fileURL: path => this.rawFileURL(path),
          // GitHub reads /docs/x.png from the repository root; an absolute
          // path whose first folder is in the project root is read that way.
          isRootRelative: path => (this.childrenByPath[''] || []).some(entry => entry.name === path.split('/')[1]),
        });
        html = sanitizeHTML(html);
        html = renderMermaidPlaceholders(html);
        html = highlightMarkdownCode(html);
        return sanitizeHTML(html);
      },

      // handleMarkdownLinkClick opens wikilinks and relative links of a
      // previewed note in the file browser, and scrolls to linked headings.
      handleMarkdownLinkClick(event) {
        const link = event.target?.closest?.('.file-browser-markdown a');
        if (!link || event.defaultPrevented || event.button > 0 || event.metaKey || event.ctrlKey) return false;
        let path = '';
        let heading = '';
        if (link.classList.contains('wikilink')) {
          path = link.dataset.wikilinkPath || '';
          heading = link.dataset.wikilinkHeading || '';
          if (!path && !heading) {
            event.preventDefault();
            return true;
          }
        } else {
          const href = link.getAttribute('href') || '';
          if (href.startsWith('#')) {
            heading = decodeURIComponent(href.slice(1));
          } else {
            path = resolveMarkdownAssetPath(href, this.file?.path || '');
            if (!path) return false;
            const hashAt = href.indexOf('#');
            if (hashAt >= 0) heading = decodeURIComponent(href.slice(hashAt + 1));
          }
        }
        event.preventDefault();
        const open = path && path !== this.file?.path ? this.loadFile(path) : Promise.resolve();
        open.then(() => heading && this.$nextTick(() => requestAnimationFrame(() => this.scrollToMarkdownHeading(heading))));
        return true;
      },

      scrollToMarkdownHeading(heading) {
        const slug = value => String(value || '').trim().toLowerCase().replace(/[^\p{L}\p{N}]+/gu, '-').replace(/^-+|-+$/g, '');
        const want = slug(heading);
        const found = Array.from(document.querySelectorAll('.file-browser-markdown :is(h1, h2, h3, h4, h5, h6)'))
          .find(el => slug(el.textContent) === want);
        found?.scrollIntoView({block: 'start', behavior: 'smooth'});
      },

      handleMediaPreviewClick(event) {
        const mermaidTrigger = event.target?.closest?.('.mermaid-diagram .media-expand-button');
        if (mermaidTrigger) {
          event.preventDefault();
          const diagram = mermaidTrigger.closest('.mermaid-diagram');
          const svg = diagram?.querySelector('.mermaid-diagram-content svg');
          this.openMermaidLightbox(svg ? svg.outerHTML : '', 'Mermaid diagram', 'Drag to pan, pinch, wheel or buttons to zoom');
          return;
        }
        const imageTrigger = event.target?.closest?.('.file-browser-image-preview .media-expand-button, .file-browser-markdown img');
        if (!imageTrigger) return;
        event.preventDefault();
        const img = imageTrigger.matches('img') ? imageTrigger : imageTrigger.closest('.file-browser-image-preview')?.querySelector('img');
        if (!img?.src) return;
        this.openImageLightbox(img.src, img.getAttribute('data-source-path') || img.getAttribute('alt') || this.file?.path || 'Image', 'Drag to pan, pinch, wheel or buttons to zoom');
      },

      openMermaidLightbox(html, title, meta) {
        html = sanitizeMermaidSVG(html || '');
        if (!html) return;
        this.imageLightbox = {open: true, kind: 'svg', src: '', html, title: title || 'Mermaid diagram', meta: meta || 'Drag to pan, pinch, wheel or buttons to zoom', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1};
      },

      openImageLightbox(src, title, meta) {
        src = String(src || '').trim();
        if (!src) return;
        this.imageLightbox = {open: true, kind: 'image', src, html: '', title: title || 'Image', meta: meta || 'Drag to pan, pinch, wheel or buttons to zoom', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1};
      },

      closeImageLightbox() {
        this.imageLightbox = {open: false, kind: 'svg', src: '', html: '', title: '', meta: '', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1};
      },

      lightboxTransform() {
        const box = this.imageLightbox || {};
        const scale = box.baseWidth ? '' : ' scale(' + (box.zoom || 1) + ')';
        return 'translate(' + (box.panX || 0) + 'px, ' + (box.panY || 0) + 'px)' + scale;
      },

      // Zoom sets the image's or diagram's own size from its size at 100%, so
      // the browser draws SVG from its vectors and images from their pixels at
      // that size, instead of enlarging a picture of the 100% view.
      lightboxMediaStyle() {
        const box = this.imageLightbox || {};
        if (!box.baseWidth) return {};
        const zoom = box.zoom || 1;
        return {width: box.baseWidth * zoom + 'px', height: box.baseHeight * zoom + 'px', maxWidth: 'none', maxHeight: 'none'};
      },

      measureLightboxMedia() {
        const box = this.imageLightbox;
        if (!box?.open || box.baseWidth) return;
        const rect = document.querySelector(box.kind === 'svg' ? '.image-lightbox-svg svg' : '.image-lightbox-img')?.getBoundingClientRect();
        if (!rect?.width || !rect.height) return;
        box.baseWidth = rect.width / (box.zoom || 1);
        box.baseHeight = rect.height / (box.zoom || 1);
      },

      zoomLightbox(delta) {
        this.measureLightboxMedia();
        const current = Number(this.imageLightbox.zoom || 1);
        this.imageLightbox.zoom = this.clampLightboxZoom(current + delta);
      },

      clampLightboxZoom(value) {
        const zoom = Number(value || 1);
        return Math.max(0.25, Math.min(8, zoom));
      },

      resetLightboxView() {
        this.imageLightbox.baseWidth = 0; this.imageLightbox.baseHeight = 0;
        this.imageLightbox.zoom = 1; this.imageLightbox.panX = 0; this.imageLightbox.panY = 0; this.imageLightbox.pinchDistance = 0; this.imageLightbox.pinchZoom = 1;
      },

      onLightboxWheel(event) {
        event.preventDefault();
        const direction = event.deltaY < 0 ? 0.2 : -0.2;
        this.zoomLightbox(direction);
      },

      startLightboxPan(event) {
        if (!this.imageLightbox.open) return;
        this.measureLightboxMedia();
        event.preventDefault();
        event.currentTarget?.setPointerCapture?.(event.pointerId);
        const pointers = Object.assign({}, this.imageLightbox.pointers || {});
        pointers[event.pointerId] = {x: event.clientX, y: event.clientY};
        this.imageLightbox.pointers = pointers;
        const active = Object.values(pointers);
        if (active.length >= 2) {
          this.imageLightbox.dragging = false;
          this.imageLightbox.pinchDistance = this.lightboxPointerDistance(active[0], active[1]);
          this.imageLightbox.pinchZoom = Number(this.imageLightbox.zoom || 1);
          return;
        }
        this.imageLightbox.dragging = true;
        this.imageLightbox.dragX = event.clientX - (this.imageLightbox.panX || 0);
        this.imageLightbox.dragY = event.clientY - (this.imageLightbox.panY || 0);
      },

      moveLightboxPan(event) {
        const pointers = Object.assign({}, this.imageLightbox.pointers || {});
        if (pointers[event.pointerId]) {
          pointers[event.pointerId] = {x: event.clientX, y: event.clientY};
          this.imageLightbox.pointers = pointers;
          const active = Object.values(pointers);
          if (active.length >= 2) {
            event.preventDefault();
            const distance = this.lightboxPointerDistance(active[0], active[1]);
            const baseDistance = Number(this.imageLightbox.pinchDistance || distance);
            const baseZoom = Number(this.imageLightbox.pinchZoom || this.imageLightbox.zoom || 1);
            if (baseDistance > 0) this.imageLightbox.zoom = this.clampLightboxZoom(baseZoom * (distance / baseDistance));
            return;
          }
        }
        if (!this.imageLightbox.dragging) return;
        this.imageLightbox.panX = event.clientX - (this.imageLightbox.dragX || 0);
        this.imageLightbox.panY = event.clientY - (this.imageLightbox.dragY || 0);
      },

      stopLightboxPan(event) {
        const pointers = Object.assign({}, this.imageLightbox.pointers || {});
        if (event?.pointerId !== undefined) delete pointers[event.pointerId];
        this.imageLightbox.pointers = pointers;
        const active = Object.values(pointers);
        if (active.length >= 2) {
          this.imageLightbox.dragging = false;
          this.imageLightbox.pinchDistance = this.lightboxPointerDistance(active[0], active[1]);
          this.imageLightbox.pinchZoom = Number(this.imageLightbox.zoom || 1);
          return;
        }
        if (active.length === 1) {
          this.imageLightbox.dragging = true;
          this.imageLightbox.dragX = active[0].x - (this.imageLightbox.panX || 0);
          this.imageLightbox.dragY = active[0].y - (this.imageLightbox.panY || 0);
          this.imageLightbox.pinchDistance = 0;
          this.imageLightbox.pinchZoom = Number(this.imageLightbox.zoom || 1);
          return;
        }
        this.imageLightbox.dragging = false;
        this.imageLightbox.pinchDistance = 0;
        this.imageLightbox.pinchZoom = Number(this.imageLightbox.zoom || 1);
      },

      lightboxPointerDistance(a, b) {
        const dx = Number(a?.x || 0) - Number(b?.x || 0);
        const dy = Number(a?.y || 0) - Number(b?.y || 0);
        return Math.hypot(dx, dy);
      },

      renderDiagrams(root) {
        return renderMermaidDiagrams(root, {
          configure: configureMermaid,
          idPrefix: 'files-mermaid',
          errorHTML(err, source) {
            const details = errorDetails(err);
            return '<div class="mermaid-error">Mermaid render failed</div><pre class="mermaid-error-detail">' + escapeHTML(details) + '</pre><pre>' + escapeHTML(source) + '</pre>';
          }
        });
      },
    };
  };
})();
