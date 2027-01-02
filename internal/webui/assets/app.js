    const {escapeHTML, sanitizeHTML, sanitizeMermaidSVG, highlightMarkdownCode, renderMermaidPlaceholders, renderMermaidDiagrams, fillKnownMermaidDiagrams, rewriteImageSources, resolveImageSource} = window.KoderMarkdownRuntime;
    function sanitizeDiagramSVG(html) {
      if (!window.DOMPurify) return html;
      return DOMPurify.sanitize(html, {
        USE_PROFILES: {svg: true, svgFilters: true},
        ADD_TAGS: ['style'],
        ADD_ATTR: ['class', 'style'],
        FORBID_TAGS: ['script', 'iframe', 'object', 'embed', 'form', 'input', 'button', 'foreignObject']
      });
    }
    function renderMarkdownDiffBlocks(html) {
      if (!html) return html;
      const template = document.createElement('template');
      template.innerHTML = html;
      template.content.querySelectorAll('pre code.language-diff').forEach(code => {
        const diff = code.textContent || '';
        const wrapper = document.createElement('div');
        wrapper.className = 'tool-result tool-diff-markdown';
        wrapper.innerHTML = renderDiffBlock('Diff', diff);
        const pre = code.closest('pre');
        if (pre) pre.replaceWith(wrapper);
      });
      return template.innerHTML;
    }
    function isEscapedAt(text, index) {
      let slashes = 0;
      for (let i = index - 1; i >= 0 && text[i] === '\\'; i--) slashes++;
      return slashes % 2 === 1;
    }
    function findUnescaped(text, needle, start) {
      for (let i = start; i >= 0 && i < text.length; i++) {
        if (text.startsWith(needle, i) && !isEscapedAt(text, i)) return i;
      }
      return -1;
    }
    function mathTokenAt(text, index) {
      const starts = [
        {open: '$$', close: '$$', display: true},
        {open: '\\[', close: '\\]', display: true},
        {open: '\\(', close: '\\)', display: false},
        {open: '$', close: '$', display: false}
      ];
      for (const spec of starts) {
        if (!text.startsWith(spec.open, index) || isEscapedAt(text, index)) continue;
        const start = index + spec.open.length;
        if (spec.open === '$' && /\s/.test(text[start] || '')) continue;
        const end = findUnescaped(text, spec.close, start);
        if (end < 0) return null;
        const body = text.slice(start, end);
        if (!body.trim()) return null;
        if (spec.open === '$' && /\s/.test(body[body.length - 1] || '')) return null;
        return {start: index, end: end + spec.close.length, body, display: spec.display};
      }
      return null;
    }
    function renderMathHTML(source, displayMode) {
      if (!window.katex) return escapeHTML(source);
      try {
        return katex.renderToString(source, {
          displayMode,
          throwOnError: false,
          strict: 'ignore',
          trust: false,
          output: 'html'
        });
      } catch (_) {
        return escapeHTML(displayMode ? '$$' + source + '$$' : '$' + source + '$');
      }
    }
    function containsMarkdownMath(text) {
      const source = String(text || '');
      if (!/[\\$]/.test(source)) return false;
      for (let i = 0; i < source.length; i++) {
        if (mathTokenAt(source, i)) return true;
      }
      return false;
    }
    function renderMathTextNode(node) {
      const text = node.textContent || '';
      if (!/[\\$]/.test(text)) return;
      const fragment = document.createDocumentFragment();
      let offset = 0;
      let changed = false;
      while (offset < text.length) {
        let token = null;
        let tokenStart = -1;
        for (let i = offset; i < text.length; i++) {
          token = mathTokenAt(text, i);
          if (token) {
            tokenStart = i;
            break;
          }
        }
        if (!token) break;
        if (tokenStart > offset) fragment.append(document.createTextNode(text.slice(offset, tokenStart)));
        const span = document.createElement(token.display ? 'div' : 'span');
        span.className = token.display ? 'koder-math koder-math-display' : 'koder-math koder-math-inline';
        span.innerHTML = renderMathHTML(token.body, token.display);
        fragment.append(span);
        offset = token.end;
        changed = true;
      }
      if (!changed) return;
      if (offset < text.length) fragment.append(document.createTextNode(text.slice(offset)));
      node.replaceWith(fragment);
    }
    function renderMathInHTML(html) {
      if (!html || !window.katex || !containsMarkdownMath(html)) return html;
      const template = document.createElement('template');
      template.innerHTML = html;
      const ignored = 'pre, code, kbd, samp, script, style, .katex, .mermaid-diagram';
      const walker = document.createTreeWalker(template.content, NodeFilter.SHOW_TEXT, {
        acceptNode(node) {
          if (!/[\\$]/.test(node.textContent || '')) return NodeFilter.FILTER_REJECT;
          if (node.parentElement?.closest(ignored)) return NodeFilter.FILTER_REJECT;
          return NodeFilter.FILTER_ACCEPT;
        }
      });
      const nodes = [];
      while (walker.nextNode()) nodes.push(walker.currentNode);
      nodes.forEach(renderMathTextNode);
      return template.innerHTML;
    }
    function byteCount(value) {
      const source = String(value || '');
      if (window.TextEncoder) return new TextEncoder().encode(source).length;
      return unescape(encodeURIComponent(source)).length;
    }
    function formatByteCount(bytes) {
      const value = Number(bytes) || 0;
      if (value < 1024) return value + ' B';
      if (value < 1024 * 1024) return (value / 1024).toFixed(value < 10 * 1024 ? 1 : 0) + ' KB';
      return (value / (1024 * 1024)).toFixed(1) + ' MB';
    }
    function diagramPlaceholder(kind, source) {
      return '\n<div class="diagram-stream-placeholder">' + escapeHTML(kind) + ' received: ' + escapeHTML(formatByteCount(byteCount(source))) + '</div>\n';
    }
    // deferStreamingDiagrams holds back SVG that is still streaming in. Mermaid
    // blocks stay: they render as they arrive (renderMermaidPlaceholders).
    function deferStreamingDiagrams(source) {
      let text = String(source || '');
      text = text.replace(/<svg\b[\s\S]*?<\/svg>/gi, match => diagramPlaceholder('SVG', match));
      text = text.replace(/<svg\b[\s\S]*$/i, match => diagramPlaceholder('SVG', match));
      return text;
    }
    function configureMermaid() {
      if (!window.mermaid) return;
      const dark = document.documentElement.getAttribute('data-bs-theme') !== 'light';
      const theme = dark ? 'koder-dark' : 'koder-light';
      if (window.koderMermaidTheme === theme) return;
      mermaid.initialize({
        startOnLoad: false,
        securityLevel: 'strict',
        theme: 'base',
        themeVariables: koderMermaidThemeVariables(dark),
        themeCSS: koderMermaidThemeCSS(dark),
        flowchart: {htmlLabels: true, curve: 'basis', useMaxWidth: true}
      });
      window.koderMermaidTheme = theme;
    }
    function koderMermaidThemeVariables(dark) {
      const shared = {
        fontFamily: 'var(--bs-font-sans-serif)',
        fontSize: '16px',
        labelTextColor: dark ? '#f8f9fa' : '#212529',
        nodeTextColor: dark ? '#f8f9fa' : '#212529',
        titleColor: dark ? '#f8f9fa' : '#212529',
        darkTextColor: dark ? '#f8f9fa' : '#212529',
      };
      if (dark) {
        return {...shared,
          background: '#212529',
          mainBkg: '#26313d',
          secondBkg: '#1f2a35',
          tertiaryColor: '#303844',
          primaryColor: '#26313d',
          primaryTextColor: '#f8f9fa',
          primaryBorderColor: '#8bb9fe',
          secondaryColor: '#1f2a35',
          secondaryTextColor: '#f8f9fa',
          secondaryBorderColor: '#7aa2d6',
          tertiaryTextColor: '#f8f9fa',
          tertiaryBorderColor: '#91a7c5',
          textColor: '#f8f9fa',
          lineColor: '#c6d3e1',
          edgeLabelBackground: '#212529',
          clusterBkg: '#161b22',
          clusterBorder: '#8bb9fe',
          clusterTextColor: '#f8f9fa',
          noteBkgColor: '#4a3900',
          noteTextColor: '#fff3cd',
          noteBorderColor: '#ffda6a',
          actorBkg: '#26313d',
          actorBorder: '#8bb9fe',
          actorTextColor: '#f8f9fa',
          signalColor: '#f8f9fa',
          signalTextColor: '#f8f9fa',
          labelBoxBkgColor: '#212529',
          labelBoxBorderColor: '#8bb9fe',
          labelTextColor: '#f8f9fa',
        };
      }
      return {...shared,
        background: '#ffffff',
        mainBkg: '#ffffff',
        secondBkg: '#f6f8fa',
        tertiaryColor: '#e9f2ff',
        primaryColor: '#ffffff',
        primaryTextColor: '#212529',
        primaryBorderColor: '#0d6efd',
        secondaryColor: '#f6f8fa',
        secondaryTextColor: '#212529',
        secondaryBorderColor: '#6c8ebf',
        tertiaryTextColor: '#212529',
        tertiaryBorderColor: '#7aa2d6',
        textColor: '#212529',
        lineColor: '#495057',
        edgeLabelBackground: '#ffffff',
        clusterBkg: '#f8f9fa',
        clusterBorder: '#0d6efd',
        clusterTextColor: '#212529',
        noteBkgColor: '#fff3cd',
        noteTextColor: '#212529',
        noteBorderColor: '#d39e00',
        actorBkg: '#ffffff',
        actorBorder: '#0d6efd',
        actorTextColor: '#212529',
        signalColor: '#212529',
        signalTextColor: '#212529',
        labelBoxBkgColor: '#ffffff',
        labelBoxBorderColor: '#0d6efd',
        labelTextColor: '#212529',
      };
    }
    function koderMermaidThemeCSS(dark) {
      const colors = dark ? {
        canvas: '#212529',
        panel: '#2b3035',
        panelAlt: '#343a40',
        panelWarm: '#4a3900',
        border: '#8ab4f8',
        borderAlt: '#66d9ef',
        text: '#f8f9fa',
        muted: '#c6d3e1',
        noteText: '#fff3cd',
        danger: '#ff8ba0',
        success: '#75d79f',
      } : {
        canvas: '#ffffff',
        panel: '#ffffff',
        panelAlt: '#f1f5f9',
        panelWarm: '#fff3cd',
        border: '#0d6efd',
        borderAlt: '#0aa2c0',
        text: '#212529',
        muted: '#495057',
        noteText: '#212529',
        danger: '#dc3545',
        success: '#198754',
      };
      return `
        .label, .label text, .nodeLabel, .edgeLabel, .edgeLabel p, .cluster-label, .cluster-label text,
        .nodeLabel p, .nodeLabel div, .nodeLabel span, .cluster-label p, .cluster-label div, .cluster-label span,
        .actor, .actor-line, .messageText, .loopText, .noteText, .taskText, .sectionTitle,
        .legend, .legend text, text {
          fill: ${colors.text} !important;
          color: ${colors.text} !important;
          font-size: 16px !important;
        }
        .node rect, .node circle, .node ellipse, .node polygon, .node path,
        .flowchart-label, .label-container, .actor, .state, .er.entityBox {
          fill: ${colors.panel} !important;
          stroke: ${colors.border} !important;
          color: ${colors.text} !important;
        }
        .cluster rect, .section, .grid .tick, .timeline-section {
          fill: ${colors.panelAlt} !important;
          stroke: ${colors.border} !important;
        }
        .edgeLabel, .edgeLabel rect, .labelBkg, .labelBox {
          background-color: ${colors.canvas} !important;
          fill: ${colors.canvas} !important;
          color: ${colors.text} !important;
        }
        .edgePath .path, .flowchart-link, .messageLine0, .messageLine1, .transition,
        .relationshipLine, .commit-id, line, path.path {
          stroke: ${colors.muted} !important;
        }
        marker path, marker polygon {
          fill: ${colors.muted} !important;
          stroke: ${colors.muted} !important;
        }
        .note, .note rect {
          fill: ${colors.panelWarm} !important;
          stroke: ${colors.borderAlt} !important;
        }
        .noteText, .noteText tspan {
          fill: ${colors.noteText} !important;
          color: ${colors.noteText} !important;
        }
        .activation0, .activation1, .activation2 {
          fill: ${colors.panelAlt} !important;
          stroke: ${colors.borderAlt} !important;
        }
        .today, .done0, .done1 {
          fill: ${colors.success} !important;
          stroke: ${colors.success} !important;
        }
        .crit0, .crit1, .active0, .active1 {
          fill: ${colors.danger} !important;
          stroke: ${colors.danger} !important;
        }
      `;
    }
    function addedNodesNeedTranscriptEnhancement(mutations) {
      // Keep in step with enhanceDisplayedMedia: anything it enhances must
      // schedule it when added, or new messages miss their buttons.
      const selector = 'pre:not([data-copy-enhanced]), .mermaid-diagram[data-mermaid-state="pending"], .markdown-body img:not([data-lightbox-enhanced]), .markdown-body svg:not([data-lightbox-enhanced])';
      for (const mutation of mutations) {
        for (const node of mutation.addedNodes) {
          if (node.nodeType !== Node.ELEMENT_NODE) continue;
          const candidates = [];
          if (node.matches(selector)) candidates.push(node);
          candidates.push(...node.querySelectorAll(selector));
          if (candidates.some(candidate => candidate.localName !== 'svg' || !candidate.closest('.mermaid-diagram'))) return true;
        }
      }
      return false;
    }
    function markMermaidThemeDirty(root) {
      if (!root) return;
      root.querySelectorAll('.mermaid-diagram[data-mermaid-state="done"]').forEach(diagram => {
        const source = diagram.dataset.mermaidSource || '';
        if (!source) return;
        diagram.dataset.mermaidState = 'pending';
        diagram.innerHTML = '<pre>' + escapeHTML(source) + '</pre>';
      });
    }
    const markdownCache = new Map();
    const timelineMarkdownCache = new Map();
    // markdownImageContext says where image paths in chat Markdown point:
    // relative paths are in the active chat's checkout, and absolute paths
    // anywhere on the machine. The app sets it once it starts.
    let markdownImageContext = () => ({});
    // composerPreviews holds a local URL for each pasted image while it is
    // a draft: drafts are not served, and the pasted file is at hand.
    const composerPreviews = new Map();
    function markdownImageContextKey() {
      const context = markdownImageContext();
      return (context.sessionID || '') + '/' + (context.chatID || '');
    }
    function markdownCacheKey(source, options) {
      return (options.deferDiagrams ? 'defer' : 'full') + ':' + markdownImageContextKey() + ':' + source;
    }
    function markdownOptionsKey(options) {
      return (options.deferDiagrams ? 'defer' : 'full') + ':' + (options.incremental ? 'incremental' : 'static');
    }
    function cachedMarkdown(source, options, render) {
      const key = markdownCacheKey(source, options);
      if (markdownCache.has(key)) return markdownCache.get(key);
      const html = render();
      markdownCache.set(key, html);
      if (markdownCache.size > 120) markdownCache.delete(markdownCache.keys().next().value);
      return html;
    }
    function markdownCacheSize() {
      return markdownCache.size + timelineMarkdownCache.size;
    }
    function timelineMarkdownCacheKey(item, options) {
      const id = String(item?.id || item?.ID || '').trim();
      if (!id) return '';
      return id + ':' + markdownImageContextKey() + ':' + markdownOptionsKey(options || {});
    }
    function renderTimelineMarkdown(item, text, options = {}) {
      const source = String(text || '');
      if (options.incremental) return renderMarkdown(source, options);
      const key = timelineMarkdownCacheKey(item, options);
      if (!key) return renderMarkdown(source, options);
      const cached = timelineMarkdownCache.get(key);
      if (cached && cached.source === source) return cached.html;
      const html = renderMarkdown(source, options);
      timelineMarkdownCache.set(key, {source, html});
      if (timelineMarkdownCache.size > 240) timelineMarkdownCache.delete(timelineMarkdownCache.keys().next().value);
      return html;
    }
    function websocketPayloadBytes(value) {
      if (typeof value === 'string') return new Blob([value]).size;
      if (value instanceof ArrayBuffer) return value.byteLength;
      if (ArrayBuffer.isView(value)) return value.byteLength;
      if (value instanceof Blob) return value.size;
      return 0;
    }
    const timelinePageSize = 30;
    const timelineMemoryWindowSize = 120;
    const timelineCachedChatLimit = 12;
    let modelWaitLastLabel = 'Waiting for the model';
    const timelineStore = new Map();
    function renderMarkdown(text, options = {}) {
      const source = options.deferDiagrams ? deferStreamingDiagrams(text) : String(text || '');
      if (!source.trim()) return '';
      const build = () => {
        if (!window.marked) return '<pre>' + escapeHTML(source) + '</pre>';
        marked.setOptions({gfm: true, breaks: false});
        let html = marked.parse(source);
        html = sanitizeHTML(html);
        html = rewriteImageSources(html, markdownImageContext());
        html = renderMermaidPlaceholders(html, {streaming: !!options.deferDiagrams, partialLast: endsInsideMermaidFence(source)});
        html = renderMathInHTML(html);
        html = highlightMarkdownCode(html);
        html = renderMarkdownDiffBlocks(html);
        return sanitizeHTML(html);
      };
      return cachedMarkdown(source, options, build);
    }
    function endsInsideMermaidFence(source) {
      const fences = String(source || '').match(/^\s*```.*$/gm) || [];
      return fences.length % 2 === 1 && /^\s*```\s*mermaid/i.test(fences[fences.length - 1]);
    }
    function stableMarkdownPrefixLength(source) {
      const text = String(source || '');
      let inFence = false;
      let offset = 0;
      let stable = 0;
      const lines = text.split(/(\n)/);
      for (let i = 0; i < lines.length; i += 2) {
        const line = lines[i] || '';
        const newline = lines[i + 1] || '';
        if (/^\s*```/.test(line)) inFence = !inFence;
        offset += line.length + newline.length;
        if (!inFence && line.trim() === '' && newline) stable = offset;
      }
      return stable;
    }
    function renderMarkdownIntoElement(el, text, options = {}) {
      if (!el) return;
      const source = String(text || '');
      const key = JSON.stringify({deferDiagrams: !!options.deferDiagrams, incremental: !!options.incremental});
      if (el._koderMarkdownSource === source && el._koderMarkdownOptions === key) return;
      el._koderMarkdownSource = source;
      el._koderMarkdownOptions = key;
      if (!options.incremental || !source.trim()) {
        el.innerHTML = renderMarkdown(source, options);
        el._koderMarkdownStable = '';
        fillKnownMermaidDiagrams(el);
        return;
      }
      let stableNode = el.querySelector(':scope > [data-markdown-stable]');
      let tailNode = el.querySelector(':scope > [data-markdown-tail]');
      if (!stableNode || !tailNode) {
        el.textContent = '';
        stableNode = document.createElement('div');
        stableNode.dataset.markdownStable = 'true';
        tailNode = document.createElement('div');
        tailNode.dataset.markdownTail = 'true';
        el.append(stableNode, tailNode);
      }
      const stableLen = stableMarkdownPrefixLength(source);
      const stableSource = source.slice(0, stableLen);
      const tailSource = source.slice(stableLen);
      if (el._koderMarkdownStable !== stableSource) {
        stableNode.innerHTML = renderMarkdown(stableSource, options);
        el._koderMarkdownStable = stableSource;
        fillKnownMermaidDiagrams(stableNode);
      }
      tailNode.innerHTML = renderMarkdown(tailSource, options);
      fillKnownMermaidDiagrams(tailNode);
    }
    function renderTimelineMarkdownIntoElement(el, item, text, options = {}) {
      if (!el) return;
      if (options.incremental) {
        renderMarkdownIntoElement(el, text, options);
        return;
      }
      const source = String(text || '');
      const key = timelineMarkdownCacheKey(item, options) || 'inline:' + markdownOptionsKey(options);
      if (el._koderMarkdownSource === source && el._koderMarkdownOptions === key) return;
      el._koderMarkdownSource = source;
      el._koderMarkdownOptions = key;
      el.innerHTML = renderTimelineMarkdown(item, source, options);
      el._koderMarkdownStable = '';
      fillKnownMermaidDiagrams(el);
    }
    function firstValue(obj, names) {
      if (!obj) return '';
      for (const name of names) {
        const value = obj[name];
        if (value !== undefined && value !== null && value !== '') return value;
      }
      return '';
    }
    function splitLines(text) {
      const source = String(text || '').replace(/\r\n/g, '\n').replace(/\r/g, '\n');
      if (!source) return [];
      const lines = source.split('\n');
      if (lines.length > 0 && lines[lines.length - 1] === '') lines.pop();
      return lines;
    }
    function compactLines(lines, head = 2, tail = 2, minimumOmitted = 2) {
      const clean = Array.isArray(lines) ? lines.map(line => String(line ?? '')) : splitLines(lines);
      if (clean.length < head + tail + minimumOmitted) return clean.map(text => ({text}));
      const omittedEnd = tail > 0 ? clean.length - tail : clean.length;
      const expanded = clean.slice(head, omittedEnd);
      return [
        ...clean.slice(0, head).map(text => ({text})),
        {text: '... ' + expanded.length + ' lines omitted ...', omitted: true, expanded},
        ...(tail > 0 ? clean.slice(clean.length - tail).map(text => ({text})) : [])
      ];
    }
    function toolData(tool) {
      return (tool && tool.result && (tool.result.data || tool.result.Data)) || {};
    }
    function toolArgs(tool) {
      return (tool && (tool.args || tool.Args)) || {};
    }
    function toolResultText(tool) {
      const result = (tool && tool.result) || {};
      return firstValue(result, ['text', 'Text']) || firstValue(result, ['diff', 'Diff']);
    }
    function toolErrorText(tool) {
      const err = (tool && (tool.error || tool.Error)) || {};
      return firstValue(err, ['message', 'Message', 'code', 'Code']);
    }
    function toolStatus(tool) {
      return String((tool && (tool.status || tool.Status)) || '').toLowerCase();
    }
    function normalizedToolStatus(tool) {
      const status = toolStatus(tool);
      return status === 'completed' ? 'done' : status;
    }
    function toolExitCode(tool) {
      const data = toolData(tool);
      const direct = firstValue(data, ['exit_code', 'ExitCode']);
      if (direct !== '') return direct;
      const text = [toolErrorText(tool), toolResultText(tool)].join('\n');
      const match = text.match(/exit status\s+(-?\d+)/i) || text.match(/exit code\s+(-?\d+)/i);
      return match ? match[1] : '';
    }
    function toolStatusBadgeText(tool) {
      const kind = String((tool && tool.tool) || '');
      const exitCode = toolExitCode(tool);
      if ((kind === 'bash' || kind.startsWith('exec_')) && exitCode !== '') return 'exit ' + exitCode;
      return normalizedToolStatus(tool);
    }
    function toolStatusBadgeClassName(tool) {
      const status = normalizedToolStatus(tool);
      const exitCode = String(toolExitCode(tool));
      if (status === 'done' && exitCode !== '' && exitCode !== '0') return 'tool-status-badge-error';
      if (status === 'done') return 'tool-status-badge-done';
      if (status === 'running') return 'tool-status-badge-running';
      if (status === 'awaiting_approval' || status === 'awaiting_input') return 'tool-status-badge-awaiting';
      if (status === 'errored' || status === 'error' || status === 'failed' || status === 'denied') return 'tool-status-badge-error';
      if (status === 'canceled' || status === 'cancelled') return 'tool-status-badge-canceled';
      return 'tool-status-badge-pending';
    }
    // toolLineBadgeText is the status shown on a tool's one-line row: nothing
    // for a plain success, so only running, failed or waiting tools stand out.
    function toolLineBadgeText(tool) {
      const status = normalizedToolStatus(tool);
      const exitCode = String(toolExitCode(tool));
      if (status === 'done' && (exitCode === '' || exitCode === '0')) return '';
      // A command stopped on request ends with a signal; that is the expected result.
      if (status === 'done' && String((tool && tool.tool) || '') === 'exec_session' && toolAction(tool) === 'terminate') return '';
      return toolStatusBadgeText(tool);
    }
    // toolLineDetailText is a short fact after the title, such as the size of an edit.
    function toolLineDetailText(tool) {
      if (String((tool && tool.tool) || '') !== 'file_edit') return '';
      const data = toolData(tool);
      const diff = firstValue(data, ['diff', 'Diff']) || firstValue((tool && tool.result) || {}, ['diff', 'Diff']);
      let added = 0, removed = 0;
      for (const line of splitLines(diff)) {
        if (line.startsWith('+') && !line.startsWith('+++')) added++;
        else if (line.startsWith('-') && !line.startsWith('---')) removed++;
      }
      return added || removed ? '+' + added + ' \u2212' + removed : '';
    }
    // toolShowsInline reports whether a tool's result is for the user to see in
    // the transcript (images, media, offered files). Other results are in the
    // tool inspector.
    function toolShowsInline(tool) {
      const kind = String((tool && tool.tool) || '');
      if (['view_image', 'view_pdf', 'show_media', 'show_image', 'offer_file', 'browser_screenshot', 'browser_image'].includes(kind)) return true;
      if (kind === 'present') return true;
      if (kind === 'browser_capture' || kind === 'browser') return ['screenshot', 'image'].includes(toolAction(tool));
      return false;
    }
    // toolArgRows lists a tool's arguments for the inspector, long values in full.
    function toolArgRows(tool) {
      const rows = [];
      let args = toolArgs(tool);
      if (String((tool && tool.tool) || '') === 'mcp') {
        const call = mcpCallDetails(tool);
        args = {server: call.server, tool: call.name, ...call.args};
      }
      for (const [key, value] of Object.entries(args)) {
        if (value === undefined || value === null || value === '') continue;
        rows.push({label: key.replaceAll('_', ' '), value: typeof value === 'string' ? value : toolPreviewValue(value)});
      }
      return rows;
    }
    function isBareExitStatus(text) {
      return /^bash failed:\s*exit status\s+-?\d+\s*$/i.test(String(text || '').trim());
    }
    function noticeLevel(content) {
      return String(firstValue(content, ['level', 'Level']) || 'info').toLowerCase();
    }
    function noticeIcon(content) {
      const level = noticeLevel(content);
      const kind = String(firstValue(content, ['kind', 'Kind'])).toLowerCase();
      if (kind === 'interrupted') return 'bi-stop-circle';
      if (level === 'warning') return 'bi-exclamation-triangle';
      if (level === 'error' || level === 'danger') return 'bi-x-circle';
      return 'bi-info-circle';
    }
    function noticeText(content) {
      return firstValue(content, ['title', 'Title', 'text', 'Text', 'kind', 'Kind']) || 'Notice';
    }
    function noticeReasonText(reason) {
      switch (String(reason || '').toLowerCase()) {
        case 'user_interrupted': return 'user interrupted';
        case 'process_terminating': return 'process terminating';
        case 'process_restart': return 'process restarting';
        default: return String(reason || '');
      }
    }
    function noticeDetail(content) {
      const parts = [];
      for (const key of ['subtitle', 'Subtitle']) {
        const value = content && content[key];
        if (value) parts.push(String(value));
      }
      const reason = noticeReasonText(firstValue(content, ['reason', 'Reason']));
      if (reason) parts.push(reason);
      return parts.join(' · ');
    }
    function lintText(content) {
      return firstValue(content, ['text', 'Text']) || '';
    }
    function lintFiles(content) {
      const files = firstValue(content, ['files', 'Files']);
      return Array.isArray(files) ? files.filter(Boolean).join(', ') : '';
    }
    function compactionContent(item) {
      return (item && (item.content || item.Content)) || {};
    }
    function compactionSummary(item) {
      return String(firstValue(compactionContent(item), ['summary', 'Summary'])).trim();
    }
    function compactionStatus(item) {
      const status = String(firstValue(compactionContent(item), ['status', 'Status'])).trim().toLowerCase();
      return status || (compactionSummary(item) ? 'completed' : 'pending');
    }
    function compactionStatusLabel(item) {
      const status = compactionStatus(item);
      if (status === 'pending') return 'compacting';
      return status;
    }
    function compactionStatusClassName(item) {
      const status = compactionStatus(item);
      if (status === 'completed' || status === 'done') return 'tool-status-badge-done';
      if (status === 'failed' || status === 'error' || status === 'errored') return 'tool-status-badge-error';
      return 'tool-status-badge-running';
    }
    function compactionTrigger(item) {
      return String(firstValue(compactionContent(item), ['trigger', 'Trigger'])).trim().replace(/_/g, ' ');
    }
    function userMessageContent(item) {
      return (item && (item.content || item.Content)) || {};
    }
    function userMessageSourceValue(item) {
      const content = userMessageContent(item);
      const source = String(firstValue(content, ['source', 'Source'])).trim().toLowerCase();
      if (source) return source;
      const text = String(firstValue(content, ['text', 'Text'])).trim();
      if (text.startsWith('The previous turn was interrupted because the koder process was restarting.')) return 'auto_resume';
      if (text.startsWith('A tool call was interrupted by the process restart and has been marked failed.')) return 'auto_resume';
      return 'user';
    }
    function userMessageSourceLabelText(item) {
      switch (userMessageSourceValue(item)) {
        case 'steer': return 'steer';
        case 'queued': return 'queued';
        case 'rejected_steer': return 'rejected steer';
        case 'auto_generated': return 'auto-generated';
        case 'auto_resume': return 'auto-resume';
        case 'subchat': return 'subchat';
        case 'exec': return 'exec';
        case 'monitor': return 'monitor';
        case 'child_report': return 'child report';
        case 'cron': return 'cron';
        case 'memory': return 'memory';
        case 'turn_instruction': return 'turn instruction';
        default: return 'user';
      }
    }
    // Notifications are messages Koder sends on its own, shown as plain output.
    function userMessageIsNotificationSource(item) {
      return ['exec', 'monitor', 'child_report', 'cron', 'memory'].includes(userMessageSourceValue(item));
    }
    // memoryNotice reads the note that memory changed under the chat: the
    // changes are its "- " lines.
    function memoryNotice(text) {
      // Lines read "- added global memory NAME: ...", "- updated global
      // memory NAME, now: ..." or "- deleted global memory NAME".
      const changes = splitLines(text).filter(line => line.startsWith('- ')).map(line => line.slice(2).replace(/(?:, now)?:.*$/, '').trim());
      return {
        title: 'Memory changed',
        detail: changes.length > 1 ? changes[0] + ' and ' + (changes.length - 1) + ' more' : (changes[0] || ''),
        badge: '', badgeClass: '', fields: [], output: text,
      };
    }
    // plainNotice is the row for any other notification: its first line, with
    // the rest in the inspector.
    function plainNotice(text) {
      const first = splitLines(text).map(line => line.trim()).find(Boolean) || 'Notification';
      return {title: first, detail: '', badge: '', badgeClass: '', fields: [], output: text};
    }
    // execNotice reads a notification Koder sent the model on its own (exec,
    // monitor, cron, memory, a child chat's report) into the parts its one-line
    // row and the inspector show. Every notification is a row.
    // cronNotice reads the message a due or missed cron job leaves in its chat.
    function cronNotice(text) {
      const match = text.match(/^(One-shot|Recurring) cron job (\S+)(?: ("(?:[^"\\]|\\.)*"))? \(([^)]*)\)(, which this chat scheduled with the cron tool, is due| was due at [^]*? while Koder was not running)/);
      if (!match) return null;
      let label = '';
      try { label = match[3] ? JSON.parse(match[3]) : ''; } catch (_) { label = ''; }
      const missed = !match[5].startsWith(',');
      const prompt = text.includes('\n\n') ? text.slice(text.indexOf('\n\n') + 2) : text;
      return {
        title: label || (missed ? 'Missed scheduled job ' : 'Scheduled job ') + match[2],
        detail: [match[2], match[1].toLowerCase(), match[4]].join(' \u00b7 '),
        badge: missed ? 'missed' : '', badgeClass: missed ? 'tool-status-badge-error' : '',
        fields: [{label: 'job id', value: match[2]}, {label: 'schedule', value: match[1] + ' \u00b7 ' + match[4]}],
        output: prompt,
      };
    }
    function execNotice(item) {
      const source = userMessageSourceValue(item);
      if (!userMessageIsNotificationSource(item)) return null;
      const text = String(firstValue(userMessageContent(item), ['text', 'Text']) || '');
      if (source === 'cron') return cronNotice(text) || plainNotice(text);
      if (source === 'memory') return memoryNotice(text);
      if (!['exec', 'monitor'].includes(source)) return plainNotice(text);
      if (text.startsWith('Koder was restarted')) {
        const count = splitLines(text).filter(line => /^- exec_/.test(line)).length;
        const stopped = text.includes('were terminated during shutdown');
        return {
          title: 'Koder restarted: ' + count + (count === 1 ? ' process ' : ' processes ') + (stopped ? 'stopped' : 'lost'),
          detail: '', badge: stopped ? 'stopped' : 'lost', badgeClass: 'tool-status-badge-error', fields: [], output: text,
        };
      }
      const lines = splitLines(text);
      const fields = {};
      const rows = [];
      let i = 0;
      for (; i < lines.length; i++) {
        if (lines[i] === 'output:') { i++; break; }
        const match = lines[i].match(/^([a-z_]+): (.*)$/);
        if (!match) break;
        fields[match[1]] = match[2];
        rows.push({label: match[1].replaceAll('_', ' '), value: match[2]});
      }
      const output = lines.slice(i).join('\n');
      const lastOutputLine = lines.slice(i).map(line => line.trim()).filter(Boolean).pop() || '';
      const event = String(fields.event || '').replace(/^exec session /, '').replace(/ \(informational\)$/, '');
      const state = String(fields.state || '');
      let badge = '';
      let badgeClass = '';
      if (fields.exit_code !== undefined && fields.exit_code !== '0') {
        badge = 'exit ' + fields.exit_code;
        badgeClass = 'tool-status-badge-error';
      } else if (state && !state.startsWith('completed')) {
        badge = state;
        badgeClass = 'tool-status-badge-error';
      } else if (event === 'still running') {
        badge = 'running';
        badgeClass = 'tool-status-badge-running';
      }
      return {
        title: fields.description || fields.command || fields.process_id || 'Exec session',
        // Output notices carry progress lines; the latest line says more than the word "output".
        detail: [fields.process_id, event === 'output' && lastOutputLine ? lastOutputLine : event, fields.runtime].filter(Boolean).join(' \u00b7 '),
        badge, badgeClass,
        fields: rows.filter(row => !['event', 'description'].includes(row.label)),
        output: output || text,
      };
    }
    function userMessageSourceQualifierText(item) {
      const label = userMessageSourceLabelText(item);
      return label === 'user' ? '' : label;
    }
    function userMessageIconClass(item) {
      switch (userMessageSourceValue(item)) {
        case 'steer': return 'bi-emoji-smile';
        case 'queued': return 'bi-person-lines-fill';
        case 'rejected_steer': return 'bi-person-exclamation';
        case 'auto_generated': return 'bi-stars';
        case 'auto_resume': return 'bi-arrow-clockwise';
        case 'subchat': return 'bi-diagram-3';
        case 'exec': return 'bi-terminal';
        case 'monitor': return 'bi-activity';
        case 'child_report': return 'bi-diagram-3';
        case 'cron': return 'bi-alarm';
        case 'memory': return 'bi-journal-bookmark';
        case 'turn_instruction': return 'bi-signpost-split';
        default: return 'bi-person-circle';
      }
    }
    function copyOutputButton(extraClass = '') {
      const cls = ['copy-output-button', extraClass].filter(Boolean).join(' ');
      return '<button type="button" class="' + cls + '" title="Copy output" aria-label="Copy output"><i class="bi bi-copy" aria-hidden="true"></i></button>';
    }
    function toolResultHeader(title, copyable = false) {
      return '<div class="tool-result-header"><span>' + escapeHTML(title) + '</span>' + (copyable ? copyOutputButton() : '') + '</div>';
    }
    function renderToolResultLine(text, extraClass = '') {
      const cls = ['tool-result-line', extraClass].filter(Boolean).join(' ');
      return '<div class="' + cls + '" title="' + escapeHTML(text || '') + '">' + escapeHTML(text || ' ') + '</div>';
    }
    function renderCompactLines(lines, head = 2, tail = 2, minimumOmitted = 2, expandable = true) {
      return compactLines(lines, head, tail, minimumOmitted).map(line => {
        if (!line.omitted) return renderToolResultLine(line.text);
        if (!expandable) return renderToolResultLine(line.text, 'tool-result-omitted');
        const expanded = (line.expanded || []).map(text => renderToolResultLine(text)).join('');
        return '<details class="tool-result-omitted-details">' +
          '<summary class="tool-result-line tool-result-omitted" title="Expand or collapse omitted output">' + escapeHTML(line.text || '') + '</summary>' +
          '<div class="tool-result-expanded">' + expanded + '</div>' +
          '</details>';
      }).join('');
    }
    function renderCompactBlock(title, lines, extraClass = '', expandable = true) {
      const body = renderCompactLines(lines, 2, 2, 2, expandable);
      const bodyClass = ['tool-result-body', extraClass].filter(Boolean).join(' ');
      return toolResultHeader(title, true) + '<div class="' + bodyClass + '">' + body + '</div>';
    }
    function renderKeyValueBlock(title, pairs) {
      const lines = pairs.filter(pair => pair[1] !== undefined && pair[1] !== null && String(pair[1]) !== '').map(pair => pair[0] + ': ' + pair[1]);
      return renderCompactBlock(title, lines);
    }
    function renderDiffBlock(title, diff) {
      const rows = diffRows(diff).map(row => {
        const cls = 'tool-diff-line ' + row.cls;
        return '<div class="' + cls + '" title="' + escapeHTML(row.text || '') + '">' +
          '<span class="tool-diff-line-no">' + escapeHTML(row.oldLine || '') + '</span>' +
          '<span class="tool-diff-line-no">' + escapeHTML(row.newLine || '') + '</span>' +
          '<span class="tool-diff-text">' + escapeHTML(row.text || ' ') + '</span>' +
          '</div>';
      }).join('');
      return toolResultHeader(title, true) + '<div>' + (rows || '<div class="tool-result-body text-secondary">No diff</div>') + '</div>';
    }
    function diffRows(diff) {
      let oldLine = null;
      let newLine = null;
      const rows = [];
      splitLines(diff).forEach(line => {
        const hunk = parseDiffHunk(line);
        if (hunk) {
          oldLine = hunk.oldStart;
          newLine = hunk.newStart;
          return;
        }
        if (skipDiffFileLine(line)) return;
        const cls = diffLineClass(line);
        const row = {cls, text: line, oldLine: '', newLine: ''};
        if (oldLine !== null && newLine !== null) {
          if (line.startsWith('+') && !line.startsWith('+++')) {
            row.newLine = String(newLine);
            newLine++;
          } else if (line.startsWith('-') && !line.startsWith('---')) {
            row.oldLine = String(oldLine);
            oldLine++;
          } else {
            row.oldLine = String(oldLine);
            row.newLine = String(newLine);
            oldLine++;
            newLine++;
          }
        }
        rows.push(row);
      });
      return rows;
    }
    function parseDiffHunk(line) {
      const match = String(line || '').match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
      if (!match) return null;
      return {oldStart: Number(match[1]), newStart: Number(match[2])};
    }
    function skipDiffFileLine(line) {
      const text = String(line || '');
      return text.startsWith('--- ') || text.startsWith('+++ ');
    }
    function diffLineClass(line) {
      const text = String(line || '');
      if (text.startsWith('diff --git ')) return 'tool-diff-file';
      if (text.startsWith('index ') || text.startsWith('new file mode ') || text.startsWith('deleted file mode ') || text.startsWith('similarity index ') || text.startsWith('rename from ') || text.startsWith('rename to ')) return 'tool-diff-index';
      if (text.startsWith('+') && !text.startsWith('+++')) return 'tool-diff-add';
      if (text.startsWith('-') && !text.startsWith('---')) return 'tool-diff-del';
      if (text === '') return 'tool-diff-empty';
      return 'tool-diff-context';
    }
    // localImageURL turns a file path from a tool result into a URL. Tools
    // store paths relative to the project, which load from the chat's
    // checkout; absolute paths load through /api/show-image.
    function localImageURL(path, sessionID) {
      const context = markdownImageContext();
      const session = String(sessionID || context.sessionID || '');
      const query = context.chatID ? '&chat=' + encodeURIComponent(context.chatID) : '';
      const fileURL = session ? rel => '/api/sessions/' + encodeURIComponent(session) + '/files/raw?path=' + encodeURIComponent(rel) + query : null;
      return resolveImageSource(path, {...context, fileURL})?.url || '';
    }
    function imageResultSource(data) {
	  const attachment = firstValue(data, ['attachment', 'Attachment']);
	  if (attachment) {
	    const attachmentID = firstValue(attachment, ['id', 'ID']);
	    const sessionID = firstValue(data, ['session_id', 'SessionID']);
	    const name = firstValue(attachment, ['name', 'Name']);
	    if (attachmentID && sessionID) return {path: name, sourcePath: '', src: '/api/attachments/session/' + encodeURIComponent(sessionID) + '/' + encodeURIComponent(attachmentID)};
	  }
      const path = firstValue(data, ['path', 'Path']);
      const sourcePath = firstValue(data, ['source_path', 'SourcePath']) || path;
      if (!sourcePath) return {path, sourcePath: '', src: ''};
      return {path, sourcePath, src: localImageURL(sourcePath, firstValue(data, ['session_id', 'SessionID']))};
    }
    function mediaResultSource(data) {
	  const attachment = firstValue(data, ['attachment', 'Attachment']);
	  const attachmentID = firstValue(attachment, ['id', 'ID']);
	  const sessionID = firstValue(data, ['session_id', 'SessionID']);
	  const path = firstValue(data, ['path', 'Path']) || firstValue(attachment, ['name', 'Name']);
	  if (attachmentID && sessionID) return {path, src: '/api/attachments/session/' + encodeURIComponent(sessionID) + '/' + encodeURIComponent(attachmentID)};
	  const mime = firstValue(data, ['mime_type', 'MIMEType']);
	  const sourcePath = firstValue(data, ['source_path', 'SourcePath']) || path;
	  return {path, src: sourcePath && String(mime).startsWith('image/') ? localImageURL(sourcePath, sessionID) : ''};
    }
    function renderImagePreviewBlock(title, data, fallbackText, compact) {
      const image = imageResultSource(data);
      const mime = firstValue(data, ['mime_type', 'MIMEType']);
      const detail = firstValue(data, ['detail', 'Detail']);
      const summary = firstValue(data, ['summary', 'Summary']) || fallbackText || title;
      const meta = [image.path, mime, detail].filter(Boolean).join(' · ');
      if (!image.src) return renderCompactBlock(title, summary);
      const imageClass = compact ? 'tool-image-thumb-img' : 'tool-image-large-img';
      return toolResultHeader(summary || title) +
        '<div class="tool-result-body tool-image-result">' +
          '<button type="button" class="tool-image-preview ' + (compact ? 'tool-image-thumb' : 'tool-image-large') + '" data-lightbox-src="' + escapeHTML(image.src) + '" data-lightbox-title="' + escapeHTML(summary || title) + '" data-lightbox-meta="' + escapeHTML(meta) + '" title="Open image preview">' +
            '<img class="' + imageClass + '" alt="' + escapeHTML(image.path || title) + '" src="' + escapeHTML(image.src) + '">' +
            '<span class="tool-image-zoom"><i class="bi bi-arrows-fullscreen"></i></span>' +
          '</button>' +
          (meta ? '<div class="small text-secondary mt-2">' + escapeHTML(meta) + '</div>' : '') +
        '</div>';
    }
    function renderShowMediaBlock(data, fallbackText) {
	  const items = firstValue(data, ['items', 'Items']);
	  if (Array.isArray(items) && items.length) {
	    const title = firstValue(data, ['title', 'Title']) || firstValue(data, ['summary', 'Summary']) || fallbackText || ('Showed ' + items.length + ' media items');
	    const errors = firstValue(data, ['errors', 'Errors']);
	    const skipped = Array.isArray(errors) && errors.length
	      ? '<details class="tool-media-errors"><summary>' + escapeHTML(errors.length + ' skipped') + '</summary><pre>' + escapeHTML(errors.join('\n')) + '</pre></details>'
	      : '';
	    return toolResultHeader(title) + '<div class="tool-result-body tool-media-result"><div class="tool-media-gallery">' + items.map(renderShowMediaItem).join('') + '</div>' + skipped + '</div>';
	  }
	  const media = mediaResultSource(data);
	  const mime = firstValue(data, ['mime_type', 'MIMEType']);
	  const kind = firstValue(data, ['media_kind', 'MediaKind']) || (String(mime).startsWith('audio/') ? 'audio' : String(mime).startsWith('video/') ? 'video' : 'image');
	  const title = firstValue(data, ['title', 'Title']);
	  const summary = title || firstValue(data, ['summary', 'Summary']) || fallbackText || 'Showed media';
	  const meta = [media.path, mime].filter(Boolean).join(' · ');
	  if (!media.src) return renderCompactBlock('Showed media', summary);
	  if (kind === 'image') return renderImagePreviewBlock('Showed image', data, fallbackText, false);
	  const element = kind === 'audio'
	    ? '<audio class="tool-media-audio" controls preload="metadata" src="' + escapeHTML(media.src) + '"></audio>'
	    : '<video class="tool-media-video" controls preload="metadata" playsinline src="' + escapeHTML(media.src) + '"></video>';
	  return toolResultHeader(summary) + '<div class="tool-result-body tool-media-result">' + element + (meta ? '<div class="small text-secondary mt-2">' + escapeHTML(meta) + '</div>' : '') + '</div>';
    }
    function renderShowMediaItem(data) {
	  const media = mediaResultSource(data);
	  const mime = firstValue(data, ['mime_type', 'MIMEType']);
	  const kind = firstValue(data, ['media_kind', 'MediaKind']) || (String(mime).startsWith('audio/') ? 'audio' : String(mime).startsWith('video/') ? 'video' : 'image');
	  const title = firstValue(data, ['title', 'Title']) || media.path || 'Media';
	  const meta = [media.path, mime].filter(Boolean).join(' · ');
	  if (!media.src) return '<article class="tool-media-card"><div class="fw-semibold">' + escapeHTML(title) + '</div>' + (meta ? '<div class="small text-secondary">' + escapeHTML(meta) + '</div>' : '') + '</article>';
	  let element = '';
	  if (kind === 'image') {
	    element = '<button type="button" class="tool-image-preview tool-media-gallery-image" data-lightbox-src="' + escapeHTML(media.src) + '" data-lightbox-title="' + escapeHTML(title) + '" data-lightbox-meta="' + escapeHTML(meta) + '" title="Open image preview"><img alt="' + escapeHTML(title) + '" src="' + escapeHTML(media.src) + '"><span class="tool-image-zoom"><i class="bi bi-arrows-fullscreen"></i></span></button>';
	  } else if (kind === 'audio') {
	    element = '<audio class="tool-media-audio" controls preload="metadata" src="' + escapeHTML(media.src) + '"></audio>';
	  } else {
	    element = '<video class="tool-media-video" controls preload="metadata" playsinline src="' + escapeHTML(media.src) + '"></video>';
	  }
	  return '<article class="tool-media-card">' + element + '<div class="tool-media-card-title">' + escapeHTML(title) + '</div>' + (meta ? '<div class="small text-secondary">' + escapeHTML(meta) + '</div>' : '') + '</article>';
    }
    function offeredFileIcon(name, mime) {
      const filename = String(name || '').toLowerCase();
      const type = String(mime || '').toLowerCase();
      if (type.startsWith('image/')) return 'bi-file-earmark-image';
      if (type.startsWith('audio/')) return 'bi-file-earmark-music';
      if (type.startsWith('video/')) return 'bi-file-earmark-play';
      if (type === 'application/pdf') return 'bi-file-earmark-pdf';
      if (type.includes('wordprocessingml') || type === 'application/msword') return 'bi-file-earmark-word';
      if (type.includes('spreadsheetml') || type === 'application/vnd.ms-excel') return 'bi-file-earmark-excel';
      if (type.includes('presentationml') || type === 'application/vnd.ms-powerpoint') return 'bi-file-earmark-ppt';
      if (type.includes('zip') || type.includes('gzip') || type.includes('tar') || type.includes('rar') || type.includes('7z') || /\.(zip|gz|tgz|tar|rar|7z|xz|bz2|zst)$/.test(filename)) return 'bi-file-earmark-zip';
      if (type.startsWith('text/') || type.includes('json') || type.includes('xml') || type.includes('yaml')) {
        return /\.(c|cc|cpp|cs|css|go|h|hpp|html|java|js|jsx|php|py|rb|rs|sh|sql|ts|tsx|vue)$/.test(filename) ? 'bi-file-earmark-code' : 'bi-file-earmark-text';
      }
      return type === 'application/octet-stream' ? 'bi-file-earmark-binary' : 'bi-file-earmark';
    }
    function renderOfferFileBlock(data, fallbackText) {
      const token = firstValue(data, ['token', 'Token']);
      const name = firstValue(data, ['name', 'Name']) || 'download';
      const mime = firstValue(data, ['mime_type', 'MIMEType']);
      const rawSize = firstValue(data, ['size', 'Size']);
      const size = Number(rawSize) || 0;
      const title = firstValue(data, ['title', 'Title']);
      const summary = title || firstValue(data, ['summary', 'Summary']) || fallbackText || name;
      if (!token) return renderCompactBlock('Offered file', summary);
      const meta = [mime, rawSize !== '' ? formatByteCount(size) : ''].filter(Boolean).join(' · ');
      const href = '/api/offered-files/' + encodeURIComponent(token);
      return toolResultHeader(summary) +
        '<div class="tool-result-body tool-offered-file">' +
          '<i class="bi ' + offeredFileIcon(name, mime) + ' tool-offered-file-icon" aria-hidden="true"></i>' +
          '<div class="tool-offered-file-details"><div class="tool-offered-file-name">' + escapeHTML(name) + '</div>' +
            (meta ? '<div class="small text-secondary">' + escapeHTML(meta) + '</div>' : '') + '</div>' +
          '<a class="btn btn-sm btn-outline-primary tool-offered-file-download" href="' + escapeHTML(href) + '" download title="Download ' + escapeHTML(name) + '"><i class="bi bi-download"></i><span>Download</span></a>' +
        '</div>';
    }
    function readRangeLabel(args, data) {
      const requestedStart = firstValue(args, ['start_line', 'StartLine']);
      const requestedEnd = firstValue(args, ['end_line', 'EndLine']);
      if (!requestedStart && !requestedEnd) return '';
      const start = requestedStart || firstValue(data, ['start_line', 'StartLine', 'start', 'Start']);
      const end = requestedEnd || firstValue(data, ['end_line', 'EndLine', 'end', 'End']);
      if (start && end) return 'lines ' + start + '-' + end;
      if (start) return 'from line ' + start;
      if (end) return 'through line ' + end;
      return '';
    }
    // fileName is the last part of a path. Tool rows name files by it; the
    // inspector shows the whole path.
    function fileName(path) {
      return String(path || '').split('/').filter(Boolean).pop() || '';
    }
    function readTitle(path, args, data) {
      const name = fileName(path);
      const base = name ? 'Read ' + name : 'Read';
      const range = readRangeLabel(args, data);
      return range ? base + ', ' + range : base;
    }
    function chatSendMessage(args) {
      return String(firstValue(args || {}, ['message', 'Message']) || '').trim();
    }
    function mcpCallDetails(tool) {
      const args = toolArgs(tool);
      let callArgs = {};
      try {
        const parsed = JSON.parse(String(firstValue(args, ['arguments_raw', 'ArgumentsRaw']) || '{}'));
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) callArgs = parsed;
      } catch (_) {}
      return {
        server: String(firstValue(args, ['server', 'Server']) || '').trim(),
        name: String(firstValue(args, ['tool', 'Tool']) || '').trim(),
        action: String(firstValue(callArgs, ['action', 'Action']) || '').trim(),
        args: callArgs,
      };
    }
    function toolPreviewValue(value) {
      if (typeof value === 'string') return value.replace(/\s+/g, ' ').trim();
      if (value === undefined) return '';
      try { return JSON.stringify(value); } catch (_) { return String(value); }
    }
    function toolAction(tool) {
      if (String((tool && tool.tool) || '') === 'mcp') return mcpCallDetails(tool).action;
      return String(firstValue(toolArgs(tool), ['action', 'Action']) || '').trim();
    }
    function actionLabel(action) {
      const value = String(action || '').replaceAll('_', ' ').trim();
      return value ? value.charAt(0).toUpperCase() + value.slice(1) : '';
    }
    function compactCommandLabel(command) {
      const text = String(command || '').replace(/\s+/g, ' ').trim();
      if (!text) return '';
      const max = 96;
      return text.length > max ? text.slice(0, max - 1) + '…' : text;
    }
    function quoted(value) {
      const text = String(value || '').replace(/\s+/g, ' ').trim();
      return text ? '“' + text + '”' : '';
    }
    function urlLabel(value) {
      const text = String(value || '').trim();
      try {
        const url = new URL(text);
        return url.host + (url.pathname === '/' ? '' : url.pathname) + url.search + url.hash;
      } catch (_) { return text; }
    }
    function humanToolName(kind) {
      const text = String(kind || '').replaceAll('_', ' ').trim();
      return text ? text.charAt(0).toUpperCase() + text.slice(1) : 'Tool';
    }
    function jsonArrayLength(value) {
      if (Array.isArray(value)) return value.length;
      try { const parsed = JSON.parse(String(value || '')); return Array.isArray(parsed) ? parsed.length : 0; } catch (_) { return 0; }
    }
    function firstQuestion(value) {
      try {
        const parsed = Array.isArray(value) ? value : JSON.parse(String(value || '[]'));
        return String(parsed?.[0]?.question || '').trim();
      } catch (_) { return ''; }
    }
    function browserTitle(kind, action, args) {
      const target = quoted(firstValue(args, ['target', 'query', 'text']));
      switch (kind) {
        case 'browser':
          return browserActionTitle(action, args, target);
        case 'browser_tabs':
          if (action === 'create') return firstValue(args, ['url']) ? 'Open tab ' + urlLabel(firstValue(args, ['url'])) : 'Open tab';
          if (action === 'list') return 'List browser tabs';
          if (action === 'select') return 'Switch browser tab';
          if (action === 'close') return 'Close browser tab';
          break;
        case 'browser_navigation':
          if (action === 'goto') return 'Go to ' + urlLabel(firstValue(args, ['url']));
          if (action === 'reload') return 'Reload page';
          if (action === 'back') return 'Go back';
          if (action === 'forward') return 'Go forward';
          break;
        case 'browser_page':
          if (action === 'snapshot') return 'Read page';
          if (action === 'find') return target ? 'Find ' + target + ' on page' : 'Find on page';
          if (action === 'wait') return target ? 'Wait for ' + target : 'Wait for page';
          break;
        case 'browser_interact':
          if (action === 'navigate') return 'Go to ' + urlLabel(firstValue(args, ['url']));
          if (action === 'press') return 'Press ' + (firstValue(args, ['key']) || 'key');
          if (action === 'type' || action === 'fill') return target ? (action === 'type' ? 'Type into ' : 'Fill ') + target : actionLabel(action) + ' field';
          if (action === 'select') return firstValue(args, ['value']) ? 'Choose ' + quoted(firstValue(args, ['value'])) + (target ? ' in ' + target : '') : 'Choose option';
          if (action === 'scroll') return 'Scroll page';
          if (action === 'upload') return 'Upload file';
          if (action) return actionLabel(action) + (target ? ' ' + target : '');
          break;
        case 'browser_capture':
          if (action === 'screenshot') return 'Take screenshot';
          if (action === 'pdf') return 'Save page as PDF';
          if (action === 'image') return 'Save image';
          break;
        case 'browser_network':
          if (action === 'list') return 'List network requests';
          if (action === 'get_request') return 'Inspect network request';
          if (action === 'get_response_body') return firstValue(args, ['save_to_file']) ? 'Save response body to ' + fileName(firstValue(args, ['save_to_file'])) : 'Read response body';
          break;
        case 'browser_downloads':
          if (action === 'list') return 'List downloads';
          return 'Get download';
        case 'browser_download': return 'Save download';
        case 'browser_console': return 'Read browser console';
        case 'browser_evaluate': return 'Run script in page';
        case 'browser_status': return 'Check browser';
        case 'browser_task': return firstValue(args, ['goal']) ? 'Browser task: ' + String(firstValue(args, ['goal'])).replace(/\s+/g, ' ').trim() : 'Browser task';
      }
      return [actionLabel(action), humanToolName(kind)].filter(Boolean).join(' ');
    }
    // browserActionTitle names an action of the single browser tool.
    function browserActionTitle(action, args, target) {
      const engines = {chrome: 'Chrome', user_chrome: 'your Chrome', obscura: 'Obscura'};
      switch (action) {
        case 'open': {
          const where = engines[firstValue(args, ['browser'])];
          const page = firstValue(args, ['url']) ? 'Open ' + urlLabel(firstValue(args, ['url'])) : 'Open tab';
          return where ? page + ' in ' + where : page;
        }
        case 'tabs': return 'List browser tabs';
        case 'switch_tab': return 'Switch browser tab';
        case 'claim_tab': return 'Take over browser tab';
        case 'close_tab': return 'Close browser tab';
        case 'goto': return 'Go to ' + urlLabel(firstValue(args, ['url']));
        case 'back': return 'Go back';
        case 'forward': return 'Go forward';
        case 'reload': return 'Reload page';
        case 'snapshot': return 'Read page';
        case 'find': return target ? 'Find ' + target + ' on page' : 'Find on page';
        case 'wait': return target ? 'Wait for ' + target : 'Wait for page';
        case 'press': return 'Press ' + (firstValue(args, ['key']) || 'key');
        case 'type': return target ? 'Type into ' + target : 'Type into field';
        case 'fill': return target ? 'Fill ' + target : 'Fill field';
        case 'select_option': return firstValue(args, ['value']) ? 'Choose ' + quoted(firstValue(args, ['value'])) + (target ? ' in ' + target : '') : 'Choose option';
        case 'scroll': return 'Scroll page';
        case 'upload': return 'Upload file';
        case 'screenshot': return 'Take screenshot';
        case 'pdf': return 'Save page as PDF';
        case 'image': return 'Save image';
        case 'evaluate': return 'Run script in page';
        case 'console': return 'Read browser console';
        case 'requests': return 'List network requests';
        case 'request': return 'Inspect network request';
        case 'response_body': return firstValue(args, ['save_to_file']) ? 'Save response body to ' + fileName(firstValue(args, ['save_to_file'])) : 'Read response body';
        case 'downloads': return 'List downloads';
        case 'download': return 'Save download';
        case 'save_url': return 'Save ' + (firstValue(args, ['save_to_file']) ? fileName(firstValue(args, ['save_to_file'])) : urlLabel(firstValue(args, ['url'])));
        case 'status': return 'Check browser';
        case 'task': return firstValue(args, ['goal']) ? 'Browser task: ' + String(firstValue(args, ['goal'])).replace(/\s+/g, ' ').trim() : 'Browser task';
      }
      return action ? actionLabel(action) + (target ? ' ' + target : '') : 'Browser';
    }
    // toolTitleText names a tool call in plain words: what it did, and to
    // what. names resolves IDs to labels: execLabel(process id), chatName(chat
    // id) and cronLabel(job id).
    function toolTitleText(tool, names = {}) {
      const kind = String((tool && tool.tool) || '');
      const data = toolData(tool);
      const args = toolArgs(tool);
      const action = toolAction(tool);
      const path = firstValue(data, ['path', 'Path']) || firstValue(args, ['path']);
      const command = firstValue(data, ['command', 'Command']) || firstValue(args, ['command', 'cmd']);
      const description = firstValue(data, ['description', 'Description']) || firstValue(args, ['description']) || firstValue(data, ['comment', 'Comment']) || firstValue(args, ['comment']);
      const chatName = id => (names.chatName && names.chatName(id)) || 'chat';
      if (kind === 'browser' || kind.startsWith('browser_')) return browserTitle(kind, action, args);
      switch (kind) {
        case 'file_read': return readTitle(path, args, data);
        case 'file_write': return path ? 'Write ' + fileName(path) : 'Write file';
        case 'file_edit': return path ? 'Edit ' + fileName(path) : 'Edit file';
        case 'bash': {
          if ((toolStatus(tool) === 'done' || toolStatus(tool) === 'errored') && command) return 'Ran ' + command;
          return 'Run command';
        }
        case 'exec_command': return description || compactCommandLabel(command) || 'Exec';
        case 'exec_session': {
          const id = firstValue(args, ['process_id']) || firstValue(data, ['process_id', 'ProcessID']);
          const known = description || (names.execLabel && names.execLabel(id));
          const label = known ? quoted(known) : (id || 'command');
          switch (action) {
            case 'wait': return 'Wait for ' + label;
            case 'status': return 'Check ' + label;
            case 'terminate': return 'Stop ' + label;
            case 'send_input': return 'Send input to ' + label;
            case 'resize': return 'Resize ' + label;
            case 'list': return 'List running commands';
            case 'cleanup': return 'Clean up finished commands';
          }
          return actionLabel(action) + ' ' + label;
        }
        case 'exec_status': return 'Check command';
        case 'exec_list': return 'List running commands';
        case 'exec_write_stdin': return 'Send input to command';
        case 'exec_resize': return 'Resize command';
        case 'exec_terminate': return 'Stop command';
        case 'exec_cleanup': return 'Clean up finished commands';
        case 'file_grep': return 'Search files for ' + quoted(firstValue(data, ['pattern', 'Pattern']) || firstValue(args, ['pattern']));
        case 'file_glob': return 'Find files ' + (firstValue(data, ['pattern', 'Pattern']) || firstValue(args, ['pattern']));
        case 'code_search': {
          const query = quoted(firstValue(args, ['query']));
          if (action === 'workspace_symbol') return 'Find symbol ' + query;
          if (action === 'document_symbols') return 'List symbols in ' + fileName(path);
          if (action === 'definition') return 'Find definition in ' + fileName(path);
          if (action === 'references') return 'Find references in ' + fileName(path);
          if (action === 'languages') return 'List code languages';
          return 'Search code ' + query;
        }
        case 'lint': return path ? 'Check ' + fileName(path) : 'Check code';
        case 'web_fetch': return 'Fetch ' + urlLabel(firstValue(data, ['url', 'URL']) || firstValue(args, ['url']));
        case 'web_search': return description || 'Search web for ' + quoted(firstValue(data, ['query', 'Query']) || firstValue(args, ['query']));
        case 'tool_search': {
          const query = String(firstValue(args, ['query']) || '').trim();
          if (query.startsWith('select:')) return 'Load tool ' + query.slice(7).split(',').map(name => name.trim()).filter(Boolean).join(', ');
          return 'Find tools for ' + quoted(query);
        }
        case 'view_image': return path ? 'View ' + fileName(path) : 'View image';
        case 'view_pdf': {
          const page = firstValue(args, ['page', 'pages']);
          return (path ? 'View ' + fileName(path) : 'View PDF') + (page ? ', page ' + page : '');
        }
        case 'show_media': return path ? 'Show ' + fileName(path) : 'Show media';
        case 'show_image': return path ? 'Show image ' + path : 'Show image';
        case 'offer_file': return path ? 'Offer ' + fileName(path) : 'Offer file';
        case 'present': {
          const title = firstValue(args, ['title']);
          if (action === 'media') return title ? 'Show ' + title : (path ? 'Show ' + fileName(path) : 'Show media');
          if (action === 'file') return 'Offer ' + (title || fileName(path) || 'file');
          return title ? 'Present ' + title : 'Present content';
        }
        case 'chats': {
          const id = firstValue(args, ['chat_id', 'ChatID']);
          switch (action) {
            case 'start': return 'Start chat' + (firstValue(args, ['title']) ? ' ' + quoted(firstValue(args, ['title'])) : '');
            case 'list': return 'List chats';
            case 'steer': return 'Steer ' + chatName(id);
            case 'queue': return 'Send message to ' + chatName(id);
            case 'interrupt': return 'Interrupt ' + chatName(id);
            case 'cancel': return 'Cancel ' + chatName(id);
            case 'archive': return 'Archive ' + chatName(id);
            case 'rename': return 'Rename ' + chatName(id);
            case 'status': return 'Check ' + chatName(id);
          }
          return [actionLabel(action), 'chat'].filter(Boolean).join(' ');
        }
        case 'chat_send': return 'Send message to ' + chatName(firstValue(args, ['chat_id', 'ChatID']));
        case 'chat_status': {
          const summary = String(firstValue(args, ['summary']) || '').replace(/\s+/g, ' ').trim();
          return summary ? 'Report progress: ' + summary : 'Report progress';
        }
        case 'sessions': return [actionLabel(action), 'session'].filter(Boolean).join(' ');
        case 'milestones': {
          const key = firstValue(args, ['milestone_key']);
          switch (action) {
            case 'create': return 'Add milestone ' + quoted(firstValue(args, ['title']));
            case 'list': return 'List milestones';
            case 'update': return 'Update milestone ' + (quoted(firstValue(args, ['title'])) || key);
            case 'set_dependency': return 'Make ' + key + ' wait for ' + firstValue(args, ['depends_on_key']);
            case 'archive': return 'Archive milestone ' + key;
            case 'delete': return 'Delete milestone ' + key;
          }
          return [actionLabel(action), 'milestone', key].filter(Boolean).join(' ');
        }
        case 'tasks': {
          const key = firstValue(args, ['task_key']);
          switch (action) {
            case 'create': {
              const count = jsonArrayLength(firstValue(args, ['items']));
              return count === 1 ? 'Add 1 task' : count ? 'Add ' + count + ' tasks' : 'Add tasks';
            }
            case 'list': return 'List tasks';
            case 'update': return firstValue(args, ['status']) ? 'Mark ' + key + ' ' + String(firstValue(args, ['status'])).replaceAll('_', ' ') : 'Update ' + key;
            case 'fetch_next': return 'Take the next task';
            case 'archive': return 'Archive ' + key;
            case 'delete': return 'Delete ' + key;
          }
          return [actionLabel(action), 'task', key].filter(Boolean).join(' ');
        }
        case 'memory': {
          const name = firstValue(args, ['name']);
          switch (action) {
            case 'list': return 'List memories';
            case 'get': return 'Recall ' + name;
            case 'create': return name ? 'Remember ' + name : 'Remember';
            case 'remember': return 'Remember ' + quoted(String(firstValue(args, ['content']) || '').split(/[.\n]/)[0]);
            case 'update': return 'Update memory ' + name;
            case 'delete': return 'Forget ' + name;
          }
          return ['Memory', action, name].filter(Boolean).join(' ');
        }
        case 'cron': {
          const id = firstValue(args, ['id']);
          if (action === 'create') return 'Schedule ' + (description ? quoted(description) : 'job') + (firstValue(args, ['schedule']) ? ' (' + firstValue(args, ['schedule']) + ')' : '');
          if (action === 'delete') {
            const label = names.cronLabel && names.cronLabel(id);
            return 'Cancel scheduled job ' + (label ? quoted(label) : id);
          }
          if (action === 'list') return 'List scheduled jobs';
          return 'Scheduled jobs';
        }
        case 'request_user_input': {
          const question = firstQuestion(firstValue(args, ['questions']));
          return question ? 'Ask you: ' + question : 'Ask you';
        }
        case 'skill': return 'Load skill ' + (firstValue(args, ['name']) || '');
        case 'mcp': {
          const call = mcpCallDetails(tool);
          const name = call.name.replaceAll('_', ' ');
          if (name && call.action) return actionLabel(call.action) + ' ' + name;
          return name ? humanToolName(name) : 'MCP tool';
        }
        default: return [actionLabel(action), humanToolName(kind)].filter(Boolean).join(' ');
      }
    }
    function execResultLines(data, fallback) {
      const output = firstValue(data, ['output', 'Output']);
      if (output) return output;
      const lines = [];
      const processID = firstValue(data, ['process_id', 'ProcessID']);
      const command = firstValue(data, ['command', 'Command']);
      const timeout = timeoutLabel(firstValue(data, ['timeout_ms', 'TimeoutMS']));
      const state = firstValue(data, ['state', 'State']);
      const exitCode = firstValue(data, ['exit_code', 'ExitCode']);
      if (processID) lines.push('process_id: ' + processID);
      if (command) lines.push('command: ' + command);
      if (timeout) lines.push('timeout: ' + timeout);
      if (state) lines.push('state: ' + state);
      if (exitCode !== '') lines.push('exit_code: ' + exitCode);
      return lines.length ? lines : fallback;
    }
    function execStartResultLines(data) {
      const output = firstValue(data, ['output', 'Output']);
      if (!output) return [];
      return splitLines(output);
    }
    function renderExecStartResult(data) {
      const lines = execStartResultLines(data);
      if (!lines.length) return '';
      const body = renderCompactLines(lines, 1, 0, 1, true);
      return '<div class="tool-result-body tool-result-body-mono tool-result-copy-overlay">' + copyOutputButton('copy-output-overlay') + body + '</div>';
    }
    // activityDuration is a compact elapsed time for the sidebar: 42s, 12m, 1h 05m, 2d 3h.
function activityDuration(ms) {
  if (!Number.isFinite(ms) || ms < 0) return '';
  const seconds = Math.floor(ms / 1000);
  if (seconds < 60) return seconds + 's';
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return minutes + 'm';
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return hours + 'h ' + String(minutes % 60).padStart(2, '0') + 'm';
  return Math.floor(hours / 24) + 'd ' + (hours % 24) + 'h';
}

// x-reveal shows and hides an element like x-show, but folds it open or
// shut while it fades, so the sidebar moves smoothly when things come and
// go. The value 'enter' also folds a new element open on its first render.
const revealClosed = {height: '0px', paddingTop: '0px', paddingBottom: '0px', marginTop: '0px', marginBottom: '0px', borderTopWidth: '0px', borderBottomWidth: '0px', opacity: '0'};
function revealBox(el) {
  const style = getComputedStyle(el);
  const box = {height: el.offsetHeight + 'px'};
  for (const prop of Object.keys(revealClosed)) if (prop !== 'height') box[prop] = style[prop];
  return box;
}
function revealFold(el, show, fold) {
  const from = fold.anim ? revealBox(el) : (show ? revealClosed : revealBox(el));
  fold.anim?.cancel();
  el.style.display = '';
  const to = show ? revealBox(el) : revealClosed;
  const duration = matchMedia('(prefers-reduced-motion: reduce)').matches ? 0 : 220;
  el.style.overflow = 'hidden';
  const anim = fold.anim = el.animate([from, to], {duration, easing: 'ease'});
  anim.onfinish = () => {
    if (fold.anim !== anim) return;
    fold.anim = null;
    el.style.overflow = '';
    if (!show) el.style.display = 'none';
  };
}
document.addEventListener('alpine:init', () => {
  Alpine.directive('reveal', (el, {expression}, {effect, evaluateLater}) => {
    const value = evaluateLater(expression);
    const fold = {shown: null, anim: null};
    effect(() => value(next => {
      const show = !!next;
      if (show === fold.shown) return;
      const first = fold.shown === null;
      fold.shown = show;
      if (first && next !== 'enter') {
        el.style.display = show ? '' : 'none';
        return;
      }
      revealFold(el, show, fold);
    }));
  });
});
// A row that drops out of a revealed list stays this long, folding shut.
const revealLeaveMS = 240;
// timelineIndexCache maps a rendered timeline to each item's index in it.
const timelineIndexCache = new WeakMap();
const revealLists = new Map();

function timeoutLabel(value) {
      const ms = Number(value || 0);
      if (!Number.isFinite(ms) || ms <= 0) return '';
      if (ms < 1000) return String(ms) + 'ms';
      if (ms % 60000 === 0) return String(ms / 60000) + 'm';
      if (ms % 1000 === 0) return String(ms / 1000) + 's';
      return String(ms) + 'ms';
    }
    function renderToolResult(tool) {
      const kind = String((tool && tool.tool) || '');
      const result = (tool && tool.result) || {};
      const data = toolData(tool);
      const args = toolArgs(tool);
      const status = firstValue(result, ['status', 'Status']);
      if (status === 'error' || status === 'denied') return renderCompactBlock(status, toolResultText(tool));
      if (kind === 'file_write') {
        const path = firstValue(data, ['path', 'Path']) || firstValue(args, ['path']) || 'file';
        const content = firstValue(data, ['content', 'Content']);
        const summary = firstValue(data, ['summary', 'Summary']) || toolResultText(tool);
        const diagnostics = firstValue(data, ['diagnostics', 'Diagnostics']);
        const body = content ? renderCompactBlock(summary || ('Wrote ' + path), content) : renderCompactBlock('Wrote ' + path, summary);
        return body + (diagnostics ? renderCompactBlock('Diagnostics', diagnostics, 'tool-result-body-mono') : '');
      }
      if (kind === 'file_edit') {
        const title = firstValue(data, ['summary', 'Summary']) || 'Edited file';
        const diff = firstValue(data, ['diff', 'Diff']) || firstValue(result, ['diff', 'Diff']) || toolResultText(tool);
        const diagnostics = firstValue(data, ['diagnostics', 'Diagnostics']);
        return renderDiffBlock(title, diff) + (diagnostics ? renderCompactBlock('Diagnostics', diagnostics, 'tool-result-body-mono') : '');
      }
      if (kind === 'file_read') {
        return '';
      }
      if (kind === 'bash') {
        return renderCompactBlock('Output', firstValue(data, ['output', 'Output']) || toolResultText(tool));
      }
      if (kind === 'exec_command') {
        return renderExecStartResult(data);
      }
      if (kind.startsWith('exec_')) {
        return renderCompactBlock('Result', execResultLines(data, toolResultText(tool)), 'tool-result-body-mono', true);
      }
      if (kind === 'file_glob') return renderCompactBlock('Matches', data.matches || data.Matches || toolResultText(tool));
      if (kind === 'file_grep') return renderCompactBlock('Matches', firstValue(data, ['output', 'Output']) || toolResultText(tool));
      if (kind === 'lint') {
        const title = firstValue(data, ['summary', 'Summary']) || 'Diagnostics';
        const diagnostics = firstValue(data, ['diagnostics', 'Diagnostics']) || toolResultText(tool);
        return renderCompactBlock(title, diagnostics || 'No diagnostics', 'tool-result-body-mono');
      }
      if (kind === 'web_fetch') return renderCompactBlock(firstValue(data, ['final_url', 'FinalURL', 'url', 'URL']) || 'Fetched page', firstValue(data, ['body', 'Body']) || toolResultText(tool));
      if (kind === 'web_search') {
        const items = data.items || data.Items || [];
        return renderCompactBlock('Search results', items.length ? items.map((item, idx) => (idx + 1) + '. ' + (item.title || item.Title || item.url || item.URL || '')) : toolResultText(tool));
      }
      if (kind === 'chat_send') return renderCompactBlock('Sent message', chatSendMessage(args) || toolResultText(tool));
      if (kind === 'chats' && ['queue', 'steer', 'interrupt'].includes(toolAction(tool))) return renderCompactBlock(({queue: 'Queued', steer: 'Steered', interrupt: 'Interrupted'})[toolAction(tool)] + ' message', chatSendMessage(args) || toolResultText(tool));
      if (kind === 'mcp') return renderCompactBlock(toolTitleText(tool), toolResultText(tool));
      if (kind === 'view_image') {
        return renderImagePreviewBlock('Viewed image', data, toolResultText(tool), true);
      }
	  if (kind === 'view_pdf') return renderImagePreviewBlock('Viewed PDF page', data, toolResultText(tool), true);
	  if (kind === 'show_media' || kind === 'show_image') return renderShowMediaBlock(data, toolResultText(tool));
	  if (kind === 'offer_file') return renderOfferFileBlock(data, toolResultText(tool));
	  if (kind === 'present' && toolAction(tool) === 'media') return renderShowMediaBlock(data, toolResultText(tool));
	  if (kind === 'present' && toolAction(tool) === 'file') return renderOfferFileBlock(data, toolResultText(tool));
	  if (kind === 'browser_screenshot' || kind === 'browser_image') return renderImagePreviewBlock('Browser image', data, toolResultText(tool), false);
	  if ((kind === 'browser_capture' || kind === 'browser') && (toolAction(tool) === 'screenshot' || toolAction(tool) === 'image')) return renderImagePreviewBlock('Browser image', data, toolResultText(tool), false);
	  if (kind === 'browser' || kind.startsWith('browser_')) return renderCompactBlock(firstValue(data, ['summary', 'Summary']) || kind.replaceAll('_', ' '), firstValue(data, ['text', 'Text']) || toolResultText(tool), 'tool-result-body-mono');
      return renderCompactBlock(kind || 'Tool result', toolResultText(tool));
    }
    function renderToolError(tool) {
      const kind = String((tool && tool.tool) || '');
      const data = toolData(tool);
      if (kind === 'bash') {
        const output = firstValue(data, ['output', 'Output']);
        const error = toolErrorText(tool);
        if (!output && isBareExitStatus(error)) return '';
        return renderCompactBlock('Output', output || error, 'tool-result-body-mono');
      }
      if (kind.startsWith('exec_')) {
        return renderCompactBlock('Result', execResultLines(data, toolErrorText(tool)), 'tool-result-body-mono', true);
      }
      return renderCompactBlock('Error', toolErrorText(tool));
    }
    function koderApp() {
      return {
        ws: null, reconnectTimer: null, connectWatchdog: null, websocketHealthTimer: null, lastWSMessageAt: 0, lastWSMessageBytes: 0, reconnectDelay: 150, reconnectProbe: null, nextID: 1, pending: {}, clientID: '', clientStateTimer: null, state: {}, connected: false, connecting: true, draft: '', showAccess: false, accessDraft: {},
        tabActivityIcon: null, tabActivityIconMode: null, tabAttention: '', tabWasWorking: false, tabAttentionTimer: null, tabAttentionBlink: false,
        showModels: false, modelLoading: false, modelQuery: '', modelOptions: [], modelPickerTarget: null, modelSettingsDraft: null, modelSettingsSaving: false, modelSettingsStatus: '', modelSettingsStatusKind: 'secondary',
		showSettings: false, settingsLoading: false, settingsSaving: false, settingsTab: 'overview', settings: null, settingsBaselineJSON: '', settingsStatus: '', settingsStatusKind: 'secondary', settingsHealth: {issue_count: 0, needs_setup: false, issues: []}, showBrowserEditor: false, browserExtension: null, browserExtensionTimer: null, browserExtensionTokenShown: false, searchExpanded: '', searchTests: {}, searchDragID: '', showCodexEditor: false, showClaudeEditor: false, showObservability: false,
		showPhoneBinding: false, phoneBinding: null, phoneBindingLoading: false, phoneBindingError: '', voiceDevices: [], voiceDevicesLoading: false, voiceDevicesError: '',
        showSessions: false, sessionTypeFilters: {sessions: true, chats: true, voice: true}, sessionStatusFilters: {active: true, starred: false, archived: false}, sessionSearchQuery: '', sessionSearchIDs: null, sessionSearchTimer: null, sessionSearchSeq: 0, sessionSearching: false, showSessionEditor: false, sessionEditorMode: 'create', sessionLoading: false, sessionLoadSeq: 0, sessionLoadError: '', quickChatCreating: false, showQuickPromotion: false, quickPromotion: {sessionID: '', mode: 'move_to_new_folder', projectRoot: '', discardGeneratedFiles: false, busy: false, error: ''}, folderPicker: {open: false, target: '', path: '', parent: '', folders: [], loading: false, error: ''}, hydratingSession: {active: false, id: '', title: '', error: ''}, switchingChat: {active: false, id: '', title: '', startedAt: 0}, sessionState: {project_root: '', sessions: [], quick_chats: []}, sessionDraft: {id: '', title: '', projectRoot: '', createProjectRoot: false, missingProjectRoot: '', error: ''},
        confirmationDialog: {open: false, title: '', message: '', confirmLabel: 'Confirm', danger: false}, confirmationResolver: null,
		memoryState: null, memoryEditor: null, memoryStatus: '', providerState: {providers: [], drafts: {}}, showProviderEditor: false, providerDraft: null, providerProbe: null, providerNameEdited: false, providerReprobing: {}, providerModelOptions: [], providerStatus: '', providerStatusKind: 'secondary', providerTesting: false, providerSaving: false,
		showModelDetails: false, modelDetails: null, settingsModelQuery: '', showModelConfigEditor: false, modelConfigDraft: null, modelConfigExtraBodyOpen: false, modelConfigStatus: '', modelConfigStatusKind: 'secondary',
		settingsSkillQuery: '', showSkillInspector: false, skillInspection: null, skillInspectionLoading: false,
        showMCPEditor: false, mcpDraft: null, mcpHeadersText: '{}', mcpStatus: '', mcpStatusKind: 'secondary', mcpTesting: false, mcpSaving: false,
        timelineAction: {open: false, mode: '', itemID: '', itemLabel: '', forkTitle: '', busy: false, error: ''},
        userInputModal: {batchKey: '', index: 0, answers: {}, busy: false, error: ''},
        turnDetails: {open: false, itemID: ''},
        toolInspector: {open: false, icon: '', title: '', subtitle: '', badge: '', badgeClass: '', meta: [], command: '', output: '', resultHTML: ''},
        imageLightbox: {open: false, kind: 'image', src: '', html: '', title: '', meta: '', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1},
        completion: {kind: '', query: '', start: 0, end: 0, items: [], selected: 0}, completionSeq: 0,
		browserStatus: {state: 'unknown', owned_tabs: 0}, browserStatusTimer: null, browserStatusLoading: false, browserStatusStale: false, browserTabs: [], browserTabsLoading: false, activityNow: Date.now(), activityTimer: null, revealTick: 0, revealExpired: 0, talkChatID: '', workspacePollTimer: null, scheduledJobs: {sessions: {}, chats: {}}, runningProcesses: {sessions: {}, chats: {}}, filterMenuOpen: '', cronJobModal: {open: false, jobID: ''},
		browserPreview: {open: false, tab: null, rate: Number(readPreference('browserPreviewRate', '2')), src: '', loading: false, error: '', lastUpdated: '', timer: null, generation: 0},
		browserVoice: {open: false, active: false, state: 'idle', detail: '', transcript: '', response: '', level: 0, muted: false, error: '', mode: readPreference('browserVoiceMode', 'ptt'), pttHeld: false}, browserVoiceClient: null,
		voicePresence: {occupied: false, owned_by_browser: false, device_kind: '', started_at: ''}, voicePresenceTimer: null, newChatMenuOpen: false, newChatMenuPosition: {top: '0px', right: '0px'},
		worktreeManager: {open: false, busy: false, error: '', items: []},
		chatCreator: {open: false, loading: false, busy: false, error: '', backends: [], draft: {isolation: '', title: 'Chat', backend: 'koder', workflow_role: 'orchestrator', interaction_mode: 'text', provider_id: '', model_id: '', permission_profile: '', milestone_key: '', task_ref: '', tool_states: {}}},
        theme: readPreference('theme', 'auto'), sidebarRatio: Number(readPreference('sidebarRatio', '0.22')), resizingSidebar: false, mobileSidebarOpen: false, sidebarSwipe: null, topbarMenuOpen: false, restoreChatAttempted: false, composerInitialFocusDone: false, transcriptStickToBottom: true, transcriptProgrammaticScroll: false, transcriptScrollOperation: 0, transcriptUserScrollActive: false, transcriptUserScrollTimer: null, transcriptLastItemObserver: null, transcriptObservedLastItemID: '', transcriptObservedLastItemElement: null, transcriptObservedLastItemHeight: 0, transcriptEnhancementObserver: null, transcriptEnhancementFrame: 0, transcriptEnhanceTimer: null, transcriptDOMUpdateScheduled: false, transcriptDOMUpdateCallbacks: [], scrollRestoreSeq: 0, timelineLoading: {}, timelineRepairing: {}, expandedMilestones: {}, hiddenMilestoneStatuses: readHiddenMilestoneStatuses(), showArchivedPlanning: readPreference('showArchivedPlanning', 'false') === 'true', hiddenChatStatuses: readHiddenChatStatuses(), ttsSettings: {}, ttsTestText: 'Koder TTS test.', ttsTestBusy: false, ttsAudio: null, execProcessModal: {open: false, processID: ''}, cleanupDialog: {open: false, busy: false, error: '', statuses: {idle: true, completed: true, cancelled: true, error: true}}, interruptArmedChatID: '', dragChatID: '', dragQueueID: '', composerAttachments: [], activeComposerDraftKey: '', preserveComposerDraftDuringSend: false, composerSendMenuOpen: false, composerDefaultSteer: readPreference('composerDefaultSend', 'steer') === 'steer', reasoningViews: {}, thinkingOpenItems: {}, restartRequestPending: false, restartAcknowledged: false, restartHardRequested: false, restartAgeTick: Date.now(), restartAgeTimer: null, allowSessionURLSync: false, error: '', toast: '', toastTimer: null,
        init() {
          markdownImageContext = () => {
            const sessionID = this.currentSessionID();
            const chatID = String(this.activeChatID() || '');
            const query = chatID ? '&chat=' + encodeURIComponent(chatID) : '';
            return {
              sessionID,
              chatID,
              projectRoot: this.activeCheckoutRoot(),
              fileURL: sessionID ? path => '/api/sessions/' + encodeURIComponent(sessionID) + '/files/raw?path=' + encodeURIComponent(path) + query : null,
            };
          };
          this.initializeRouteHydration();
          this.syncBrowserTabActivity();
          this.clampSidebarRatio();
          this.applyTheme();
          this.$watch('draft', () => this.writeComposerDraft());
          this.$watch('composerAttachments', () => this.writeComposerDraft());
          this.connect();
		  this.voicePresenceTimer = setInterval(() => this.refreshVoiceChatPresence(), 2000);
          window.addEventListener('resize', () => { this.resizeComposer(); if (!this.isMobileLayout()) { this.mobileSidebarOpen = false; this.topbarMenuOpen = false; } this.reportClientStateSoon(); });
          window.addEventListener('online', () => this.connectNow());
          window.addEventListener('focus', () => { this.connectNow(); this.reportClientStateSoon(); this.clearTabAttention(); });
          window.addEventListener('blur', () => this.reportClientStateSoon());
          document.addEventListener('visibilitychange', () => { if (!document.hidden) this.connectNow(); this.reportClientStateSoon(); this.clearTabAttention(); });
          document.addEventListener('click', event => {
            if (!this.handleCopyOutputClick(event)) this.handleMediaPreviewClick(event);
          });
          document.addEventListener('keydown', event => this.handleGlobalKeydown(event));
          this.restartAgeTimer = setInterval(() => { this.restartAgeTick = Date.now(); }, 30000);
          this.websocketHealthTimer = setInterval(() => this.checkWebsocketHealth(), 5000);
		  this.refreshBrowserStatus();
		  this.browserStatusTimer = setInterval(() => this.refreshBrowserStatus(), 5000);
		  // Runtimes in the sidebar's activity list tick while it shows anything.
		  this.activityTimer = setInterval(() => { if (this.activityItems().length || this.activeRetry()) this.activityNow = Date.now(); }, 1000);
		  // Git status follows the workspace on its own: the server watches files
		  // where it can, and a visible page asks it to check every 10 seconds.
		  this.workspacePollTimer = setInterval(() => {
			if (document.visibilityState !== 'visible' || !this.workspaceSessionMode() || !this.ws || this.ws.readyState !== WebSocket.OPEN) return;
			if (this.activeWorktree()) {
              this.rpc('refresh_workspace', {}).then(result => { this.applyWorkspaceDelta(result); this.applyGitDelta(result); }).catch(() => {});
            } else this.rpc('poll_workspace', {}).catch(() => {});
		  }, 10000);
          this.$nextTick(() => { this.resizeComposer(); this.updateTranscriptStickiness(); this.observeTranscriptEnhancements(); this.scheduleTranscriptEnhancement(); this.observeLastTranscriptItem(); });
        },
        initializeRouteHydration() {
          const route = this.selectionFromLocation();
          if (!route.sessionID) return;
          this.hydratingSession = {active: true, id: route.sessionID, title: route.chatID ? 'Loading chat' : 'Loading session', error: ''};
        },
        handleGlobalKeydown(event) {
          if (!event || event.defaultPrevented || event.isComposing) return;
          if (event.key === 'Escape') {
            if (this.topbarMenuOpen) {
              event.preventDefault();
              this.closeTopbarMenu();
              return;
            }
            if (this.mobileSidebarOpen) {
              event.preventDefault();
              this.closeMobileSidebar();
              return;
            }
            if (this.modalOpenName()) return;
            if (!this.chatInterruptible()) return;
            event.preventDefault();
            this.interruptChat();
            return;
          }
          if (!this.shouldFocusComposerForKey(event)) return;
          event.preventDefault();
          this.focusComposerAndInsert(event.key);
        },
        shouldFocusComposerForKey(event) {
          if (!event || event.ctrlKey || event.metaKey || event.altKey) return false;
          if (event.key.length !== 1) return false;
          if (this.mobileSidebarOpen) return false;
          if (this.modalOpenName()) return false;
          if (this.textEntryActive()) return false;
          return !!this.$refs?.composerInput;
        },
        textEntryActive() {
          const el = document.activeElement;
          if (!el || el === document.body || el === document.documentElement) return false;
          if (el.isContentEditable) return true;
          const tag = String(el.tagName || '').toLowerCase();
          if (tag === 'textarea' || tag === 'select') return true;
          if (tag !== 'input') return false;
          const type = String(el.getAttribute('type') || 'text').toLowerCase();
          return !['button', 'checkbox', 'color', 'file', 'hidden', 'image', 'radio', 'range', 'reset', 'submit'].includes(type);
        },
        copyText(text, label = 'Copied output') {
          text = String(text || '');
          if (!text) return Promise.resolve(false);
          if (navigator.clipboard?.writeText) {
            return navigator.clipboard.writeText(text).then(() => {
              this.showToast(label);
              return true;
            }).catch(() => {
              this.showToast('Could not copy output');
              return false;
            });
          }
          const input = document.createElement('textarea');
          input.value = text;
          input.setAttribute('readonly', '');
          input.style.cssText = 'position:fixed;opacity:0;pointer-events:none';
          document.body.appendChild(input);
          input.select();
          let copied = false;
          try { copied = document.execCommand('copy'); } catch (_) {}
          input.remove();
          this.showToast(copied ? label : 'Could not copy output');
          return Promise.resolve(copied);
        },
        copyableOutputText(trigger) {
          const pre = trigger?.closest?.('pre') || trigger?.closest?.('.copyable-mono')?.querySelector('pre');
          if (pre) {
            const code = pre.querySelector('code');
            if (code) return code.textContent || '';
            const clone = pre.cloneNode(true);
            clone.querySelectorAll('.copy-output-button').forEach(button => button.remove());
            return clone.textContent || '';
          }
          const header = trigger?.closest?.('.tool-result-header');
          const scope = header?.nextElementSibling || trigger?.closest?.('.tool-result-body');
          if (!scope) return '';
          const diffLines = Array.from(scope.querySelectorAll('.tool-diff-line')).map(line => line.querySelector('.tool-diff-text')?.textContent || '');
          if (diffLines.length) return diffLines.join('\n');
          const lines = Array.from(scope.querySelectorAll('.tool-result-line:not(summary)')).map(line => line.textContent || '');
          if (lines.length) return lines.join('\n');
          return scope.textContent || '';
        },
        handleCopyOutputClick(event) {
          const trigger = event?.target?.closest?.('.copy-output-button');
          if (!trigger) return false;
          event.preventDefault();
          event.stopPropagation();
          this.copyText(this.copyableOutputText(trigger));
          return true;
        },
        focusComposerAndInsert(text) {
          const el = this.$refs?.composerInput;
          if (!el) return;
          el.focus();
          this.insertComposerText(text);
        },
        handleMediaPreviewClick(event) {
          const trigger = event.target?.closest?.('[data-lightbox-src], [data-lightbox-svg], .mermaid-diagram .media-expand-button');
          if (!trigger) return;
          event.preventDefault();
          if (trigger.matches('.mermaid-diagram .media-expand-button')) {
            const diagram = trigger.closest('.mermaid-diagram');
            const svg = diagram?.querySelector('.mermaid-diagram-content svg');
            this.openMermaidLightbox(svg ? svg.outerHTML : '', 'Mermaid diagram', 'Drag to pan, pinch, wheel or buttons to zoom');
            return;
          }
          if (trigger.dataset.lightboxSvg) {
            this.openSVGLightbox(trigger.dataset.lightboxSvg || '', trigger.dataset.lightboxTitle || 'SVG preview', trigger.dataset.lightboxMeta || 'Drag to pan, pinch, wheel or buttons to zoom');
            return;
          }
          this.openImageLightbox(trigger.dataset.lightboxSrc || '', trigger.dataset.lightboxTitle || '', trigger.dataset.lightboxMeta || '');
        },
        openImageLightbox(src, title, meta) {
          if (!src) return;
          this.imageLightbox = {open: true, kind: 'image', src, html: '', title: title || 'Image preview', meta: meta || 'Drag to pan, pinch, wheel or buttons to zoom', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1};
        },
        openSVGLightbox(html, title, meta) {
          html = sanitizeDiagramSVG(html || '');
          if (!html) return;
          this.imageLightbox = {open: true, kind: 'svg', src: '', html, title: title || 'SVG preview', meta: meta || 'Drag to pan, pinch, wheel or buttons to zoom', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1};
        },
        openMermaidLightbox(html, title, meta) {
          html = sanitizeMermaidSVG(html || '');
          if (!html) return;
          this.imageLightbox = {open: true, kind: 'svg', src: '', html, title: title || 'Mermaid diagram', meta: meta || 'Drag to pan, pinch, wheel or buttons to zoom', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1};
        },
        closeImageLightbox() {
          this.imageLightbox = {open: false, kind: 'image', src: '', html: '', title: '', meta: '', zoom: 1, panX: 0, panY: 0, dragging: false, dragX: 0, dragY: 0, pointers: {}, pinchDistance: 0, pinchZoom: 1};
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
        applyTheme() {
          const resolved = this.theme === 'auto' ? (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light') : this.theme;
          const previous = document.documentElement.getAttribute('data-bs-theme') || '';
          document.documentElement.setAttribute('data-bs-theme', resolved);
          configureMermaid();
          if (previous && previous !== resolved) {
            markMermaidThemeDirty(this.transcriptElement());
            this.scheduleTranscriptEnhancement();
          }
        },
        appShellStyle() { return '--sidebar-width: ' + this.sidebarWidth() + 'px;'; },
        isMobileLayout() { return (window.innerWidth || 0) <= 900; },
        openMobileSidebar() { this.mobileSidebarOpen = true; this.reportClientStateSoon(); },
        closeMobileSidebar() { this.mobileSidebarOpen = false; this.sidebarSwipe = null; this.reportClientStateSoon(); },
        // A swipe to the right on the open sidebar closes it, as the
        // panel slides in from the right edge. The panel follows the
        // finger; a vertical drag scrolls it instead.
        sidebarTouchStart(ev) {
          if (!this.mobileSidebarOpen || ev.touches.length !== 1) return;
          const t = ev.touches[0];
          this.sidebarSwipe = {x: t.clientX, y: t.clientY, dx: 0, horizontal: null};
        },
        sidebarTouchMove(ev) {
          const swipe = this.sidebarSwipe;
          if (!swipe || ev.touches.length !== 1) return;
          const t = ev.touches[0];
          const dx = t.clientX - swipe.x, dy = t.clientY - swipe.y;
          if (swipe.horizontal === null && Math.hypot(dx, dy) > 8) swipe.horizontal = Math.abs(dx) > Math.abs(dy) * 1.2;
          if (!swipe.horizontal) return;
          swipe.dx = Math.max(0, dx);
          ev.currentTarget.style.transition = 'none';
          ev.currentTarget.style.transform = `translateX(${swipe.dx}px)`;
        },
        sidebarTouchEnd(ev) {
          const swipe = this.sidebarSwipe;
          this.sidebarSwipe = null;
          if (!swipe?.horizontal) return;
          const el = ev.currentTarget;
          el.style.transition = '';
          el.style.transform = '';
          if (swipe.dx > Math.min(90, el.offsetWidth / 3)) this.closeMobileSidebar();
        },
        toggleTopbarMenu() { this.topbarMenuOpen = !this.topbarMenuOpen; },
        closeTopbarMenu() { this.topbarMenuOpen = false; },
        sidebarWidth() {
          const width = window.innerWidth || 1440;
          return Math.round(Math.max(280, Math.min(640, width * this.sidebarRatio)));
        },
        clampSidebarRatio() {
          if (!Number.isFinite(this.sidebarRatio)) this.sidebarRatio = 0.22;
          this.sidebarRatio = Math.max(0.16, Math.min(0.45, this.sidebarRatio));
        },
        startSidebarResize(ev) {
          if (window.innerWidth <= 900) return;
          ev.preventDefault();
          this.resizingSidebar = true;
          const move = event => {
            const width = window.innerWidth || 1;
            this.sidebarRatio = Math.max(0.16, Math.min(0.45, (width - event.clientX) / width));
          };
          const stop = () => {
            this.resizingSidebar = false;
            this.clampSidebarRatio();
            writePreference('sidebarRatio', this.sidebarRatio.toFixed(4));
            window.removeEventListener('pointermove', move);
            window.removeEventListener('pointerup', stop);
            window.removeEventListener('pointercancel', stop);
          };
          window.addEventListener('pointermove', move);
          window.addEventListener('pointerup', stop);
          window.addEventListener('pointercancel', stop);
          move(ev);
        },
        connect() {
          if (this.ws && this.ws.readyState === WebSocket.OPEN) {
            this.handleSocketOpen(this.ws);
            return;
          }
          if (this.ws && this.ws.readyState === WebSocket.CONNECTING) return;
          if (this.reconnectTimer) {
            clearTimeout(this.reconnectTimer);
            this.reconnectTimer = null;
          }
          const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
          const route = this.selectionFromLocation();
          const params = new URLSearchParams();
          if (route.sessionID) params.set('session', route.sessionID);
          if (route.chatID) params.set('chat', route.chatID);
          const query = params.toString();
          const ws = new WebSocket(proto + '//' + location.host + '/ws' + (query ? '?' + query : ''));
          this.ws = ws;
          this.connecting = true;
          this.connected = false;
          if (this.connectWatchdog) clearTimeout(this.connectWatchdog);
          this.connectWatchdog = setTimeout(() => {
            if (this.ws !== ws) return;
            if (ws.readyState === WebSocket.OPEN && !this.connected) {
              this.handleSocketOpen(ws);
              return;
            }
            if (ws.readyState === WebSocket.CONNECTING) ws.close();
          }, 500);
          ws.onopen = () => this.handleSocketOpen(ws);
          ws.onerror = () => {
            if (this.ws === ws && ws.readyState !== WebSocket.CLOSED) ws.close();
          };
          ws.onclose = () => {
            if (this.ws !== ws) return;
            if (this.connectWatchdog) {
              clearTimeout(this.connectWatchdog);
              this.connectWatchdog = null;
            }
            this.connecting = true;
            this.connected = false;
            this.rejectPending('connection closed');
            this.scheduleReconnect();
          };
          ws.onmessage = ev => {
            if (this.ws !== ws) return;
            this.lastWSMessageAt = Date.now();
            this.lastWSMessageBytes = websocketPayloadBytes(ev.data);
            try {
              this.onMessage(JSON.parse(ev.data));
            } catch (err) {
              console.error('websocket message failed', err, ev.data);
              this.error = (err && err.message) || 'websocket message failed';
              this.reconnectStaleSocket(ws, 'websocket message failed');
            }
          };
          queueMicrotask(() => {
            if (this.ws === ws && ws.readyState === WebSocket.OPEN && !this.connected) this.handleSocketOpen(ws);
          });
        },
        handleSocketOpen(ws) {
          if (this.ws !== ws || this.connected) return;
          if (this.connectWatchdog) {
            clearTimeout(this.connectWatchdog);
            this.connectWatchdog = null;
          }
          this.connecting = false;
          this.connected = true;
          this.lastWSMessageAt = Date.now();
          this.reconnectDelay = 150;
          this.rpcOn(ws, 'hello', {}).then(hello => this.applyHello(hello)).catch(err => {
            this.error = (err && err.message) || 'failed to load session';
          });
        },
        checkWebsocketHealth() {
          if (!this.ws || this.ws.readyState !== WebSocket.OPEN || !this.connected) return;
          if (!this.lastWSMessageAt) {
            this.lastWSMessageAt = Date.now();
            return;
          }
          if (Date.now() - this.lastWSMessageAt <= 45000) return;
          this.reconnectStaleSocket(this.ws, 'connection stale');
        },
        reconnectStaleSocket(ws, reason) {
          if (!ws || this.ws !== ws) return;
          this.ws = null;
          this.connecting = true;
          this.connected = false;
          this.rejectPending(reason || 'connection stale');
          try { ws.close(); } catch (_) {}
          this.connectWhenReady();
        },
        connectNow() {
          if (this.reconnectTimer) {
            clearTimeout(this.reconnectTimer);
            this.reconnectTimer = null;
          }
          this.connectWhenReady();
        },
        scheduleReconnect() {
          if (this.reconnectTimer) return;
          const delay = this.reconnectDelay;
          this.reconnectDelay = Math.min(2000, Math.round(this.reconnectDelay * 1.6));
          this.reconnectTimer = setTimeout(() => {
            this.reconnectTimer = null;
            this.connectWhenReady();
          }, delay);
        },
        connectWhenReady() {
          if (this.ws && (this.ws.readyState === WebSocket.OPEN || this.ws.readyState === WebSocket.CONNECTING)) {
            this.connect();
            return;
          }
          if (this.reconnectProbe) return;
          this.connecting = true;
          this.connected = false;
          const controller = new AbortController();
          this.reconnectProbe = controller;
          const timeout = setTimeout(() => controller.abort(), 1000);
          fetch('/api/health', {cache: 'no-store', signal: controller.signal})
            .then(resp => {
              if (!resp.ok) throw new Error('server not ready');
              this.reconnectProbe = null;
              this.connect();
            })
            .catch(() => {
              if (this.reconnectProbe === controller) {
                this.reconnectProbe = null;
                this.scheduleReconnect();
              }
            })
            .finally(() => clearTimeout(timeout));
        },
        connectionLabel() {
          if (this.connected) return 'Online';
          if (this.connecting) return 'Reconnecting';
          return 'Offline';
        },
        connectionBadgeClass() {
          if (this.connected) return 'text-bg-success';
          if (this.connecting) return 'text-bg-primary';
          return 'text-bg-danger';
        },
        restartNeeded() {
          return !!(this.state.restart_needed || this.state.RestartNeeded);
        },
        restartButtonClass() {
          if (this.restartHardRequested) return 'btn-danger';
          return 'restart-pending';
        },
        restartButtonLabel() {
          if (this.restartHardRequested) return 'Hard restart';
          if (this.restartAcknowledged) return 'Restart requested';
          return 'Restart pending';
        },
        restartButtonIcon() {
          if (this.restartRequestPending) return 'bi-hourglass-split';
          if (this.restartHardRequested) return 'bi-x-octagon-fill';
          if (this.restartAcknowledged) return 'bi-check-circle-fill';
          return 'bi-arrow-clockwise';
        },
        restartBuildInfo() {
          return this.state.restart_build || this.state.RestartBuild || {};
        },
        currentBuildInfo() {
          return this.state.build || this.state.Build || {};
        },
        shortBuildCommit(build) {
          let commit = String(build.commit || build.Commit || '').trim();
          if (!commit) return '';
          if (commit.length > 12) commit = commit.slice(0, 12);
          if (String(build.dirty || build.Dirty || '').trim() === 'true') commit += '-dirty';
          return commit;
        },
        formatBuildTimestamp(raw, includeDate = false) {
          raw = String(raw || '').trim();
          if (!raw || raw === 'unknown') return '';
          const date = new Date(raw);
          if (!Number.isFinite(date.getTime())) return raw;
          const pad = (value) => String(value).padStart(2, '0');
          const time = pad(date.getHours()) + ':' + pad(date.getMinutes()) + ':' + pad(date.getSeconds());
          if (!includeDate) return time;
          return date.getFullYear() + '-' + pad(date.getMonth() + 1) + '-' + pad(date.getDate()) + ' ' + time;
        },
        currentBuildLabel() {
          const build = this.currentBuildInfo();
          const version = String(build.version || build.Version || '').trim();
          const built = this.formatBuildTimestamp(build.build_time || build.BuildTime);
          if (version && built) return version + ' · ' + built;
          return version || built || this.shortBuildCommit(build);
        },
        currentBuildTitle() {
          const build = this.currentBuildInfo();
          const parts = [];
          const name = String(build.name || build.Name || 'koder').trim();
          const version = String(build.version || build.Version || '').trim();
          const commit = String(build.commit || build.Commit || '').trim();
          const dirty = String(build.dirty || build.Dirty || '').trim();
          const built = this.formatBuildTimestamp(build.build_time || build.BuildTime, true);
          if (version) parts.push(name + ' ' + version);
          if (commit) parts.push('commit: ' + commit + (dirty === 'true' ? ' (dirty)' : ''));
          if (built) parts.push('built: ' + built);
          return parts.join('\n') || 'Current build';
        },
        restartBuildCommitLabel() {
          const build = this.restartBuildInfo();
          let commit = String(build.commit || build.Commit || '').trim();
          const fromBuildID = !commit;
          if (fromBuildID) commit = String(build.build_id || build.BuildID || '').trim().split(/\s+@\s+/)[0] || '';
          if (!commit) return '';
          if (!fromBuildID && String(build.dirty || build.Dirty || '').trim() === 'true') commit += '-dirty';
          return commit;
        },
        restartBuildAgeLabel() {
          const build = this.restartBuildInfo();
          const raw = String(build.build_time || build.BuildTime || '').trim();
          if (!raw || raw === 'unknown') return '';
          const built = Date.parse(raw);
          if (!Number.isFinite(built)) return '';
          const elapsed = Math.max(0, (this.restartAgeTick || Date.now()) - built);
          const second = 1000, minute = 60 * second, hour = 60 * minute, day = 24 * hour;
          if (elapsed < minute) return Math.max(1, Math.floor(elapsed / second)) + 's ago';
          if (elapsed < hour) return Math.floor(elapsed / minute) + 'm ago';
          if (elapsed < day) return Math.floor(elapsed / hour) + 'h ago';
          return Math.floor(elapsed / day) + 'd ago';
        },
        restartBuildLabel() {
          const commit = this.restartBuildCommitLabel();
          if (!commit) return '';
          const age = this.restartBuildAgeLabel();
          return age ? commit + ' (' + age + ')' : commit;
        },
        restartButtonTitle() {
          const build = this.restartBuildLabel();
          const suffix = build ? '\nAvailable build: ' + build : '';
          if (this.restartRequestPending) return (this.restartAcknowledged ? 'Requesting hard restart' : 'Requesting restart') + suffix;
          if (this.restartHardRequested) return 'Hard restart acknowledged' + suffix;
          if (this.restartAcknowledged) return 'Restart acknowledged; press again for hard restart' + suffix;
          return 'New koder build is ready; restart koder' + suffix;
        },
        requestRestart() {
          if (this.restartRequestPending || this.restartHardRequested) return;
          const hard = !!this.restartAcknowledged;
          this.restartRequestPending = true;
          this.rpc('restart_process', {hard}).then(() => {
            this.restartRequestPending = false;
            if (hard) {
              this.restartHardRequested = true;
            } else {
              this.restartAcknowledged = true;
            }
          }).catch(err => {
            this.restartRequestPending = false;
            this.showToast(err.message);
          });
        },
        applyHello(hello) {
          if (hello && hello.asset_hash && window.KODER_ASSET_HASH && hello.asset_hash !== window.KODER_ASSET_HASH) {
            location.reload();
            return;
          }
          this.clientID = (hello && hello.client_id) || this.clientID || '';
          this.applyState((hello && hello.state) || hello || {}, {scrollToBottom: true});
		  this.refreshBrowserStatus();
          this.focusComposerAfterInitialLoad();
          this.reportClientStateSoon();
          if (window.performance && performance.mark) {
            performance.clearMarks('koder-ready');
            performance.mark('koder-ready');
          }
        },
        onMessage(msg) {
          if (msg.type) { this.onPush(msg); return; }
          const p = this.pending[msg.id]; if (!p) return; delete this.pending[msg.id];
          if (msg.ok) { p.resolve(msg.result); return; }
          const error = new Error(msg.error || 'rpc failed');
          error.code = msg.error_code || '';
          p.reject(error);
        },
        onPush(msg) {
          if (msg.type === 'heartbeat') return;
          if (msg.type === 'snapshot') this.applyState(msg.payload);
          if (msg.type === 'state_delta') this.applyStateDelta(msg.payload);
          if (msg.type === 'chat_delta') this.applyChatDelta(msg.payload);
          if (msg.type === 'planning_delta') this.applyPlanningDelta(msg.payload);
          if (msg.type === 'tasks_delta') this.applyTasksDelta(msg.payload);
          if (msg.type === 'restart_delta') this.applyRestartDelta(msg.payload);
          if (msg.type === 'session_delta') this.applySessionDelta(msg.payload);
          if (msg.type === 'sessions_delta') this.applySessionsDelta(msg.payload);
          if (msg.type === 'selection_delta') this.applySelectionDelta(msg.payload);
          if (msg.type === 'workspace_delta') this.applyWorkspaceDelta(msg.payload);
          if (msg.type === 'git_delta') this.applyGitDelta(msg.payload);
          if (msg.type === 'scheduled_jobs') this.applyScheduledJobs(msg.payload);
          if (msg.type === 'running_processes') this.applyRunningProcesses(msg.payload);
          if (msg.type === 'browser_tabs') this.refreshBrowserStatus();
          if (msg.type === 'theme') { this.theme = msg.payload.theme || 'auto'; writePreference('theme', this.theme); this.applyTheme(); }
        },
        applyStateDelta(delta) {
          if (!delta) return;
          delta = {...delta};
          const incomingSessionID = String(delta.session?.id || delta.session?.ID || delta.Session?.id || delta.Session?.ID || '').trim();
          const currentSessionID = String(this.state.session?.id || this.state.session?.ID || '').trim();
          const sameSession = !incomingSessionID || !currentSessionID || incomingSessionID === currentSessionID;
          delete delta.session; delete delta.Session;
          delete delta.chats; delete delta.Chats;
          delete delta.chat_statuses; delete delta.ChatStatuses;
          delete delta.active_chat_id; delete delta.ActiveChatID;
          delete delta.snapshot; delete delta.Snapshot;
          if (!sameSession) {
            delete delta.milestones; delete delta.Milestones;
            delete delta.tasks; delete delta.Tasks;
            delete delta.tasks_by_milestone; delete delta.TasksByKey;
          }
          delete delta.context_window; delete delta.ContextWindow;
          delete delta.model_info; delete delta.ModelInfo;
          const seq = ++this.scrollRestoreSeq;
          const scroll = this.transcriptScrollState();
          this.state = {...this.state, ...delta};
          this.applyTheme();
          this.error = this.state.error || '';
          this.syncInterruptArmed();
          this.afterTranscriptDOMUpdate(() => {
            if (seq === this.scrollRestoreSeq) this.reconcileTranscriptScroll(scroll);
          });
          this.reportClientStateSoon();
        },
        applyRestartDelta(delta) {
          if (!delta) return;
          const needed = !!(delta.restart_needed || delta.RestartNeeded);
          this.state.restart_needed = needed;
          this.state.RestartNeeded = needed;
          if (delta.restart_build !== undefined || delta.RestartBuild !== undefined) {
            const build = delta.restart_build || delta.RestartBuild || {};
            this.state.restart_build = build;
            this.state.RestartBuild = build;
          }
          if (!needed) {
            this.restartRequestPending = false;
            this.restartAcknowledged = false;
            this.restartHardRequested = false;
            this.state.restart_build = {};
            this.state.RestartBuild = {};
          }
          this.reportClientStateSoon();
        },
        applyPlanningDelta(delta) {
          if (!delta) return;
          if (delta.milestones !== undefined) { this.state.milestones = delta.milestones; this.state.Milestones = delta.milestones; }
          if (delta.tasks !== undefined) { this.state.tasks = delta.tasks; this.state.Tasks = delta.tasks; }
          if (delta.tasks_by_milestone !== undefined) { this.state.tasks_by_milestone = delta.tasks_by_milestone; this.state.TasksByKey = delta.tasks_by_milestone; }
          this.reportClientStateSoon();
        },
        applyTasksDelta(delta) {
          if (!delta) return;
          if (delta.tasks !== undefined) { this.state.tasks = delta.tasks; this.state.Tasks = delta.tasks; }
          this.reportClientStateSoon();
        },
        applySessionDelta(delta) {
          if (!delta || !delta.session) return;
          const id = String(delta.session.id || delta.session.ID || '').trim();
          const sessions = (this.state.sessions || this.state.Sessions || []).slice();
          const idx = sessions.findIndex(item => String(item.id || item.ID || '') === id);
          if (idx >= 0) sessions[idx] = delta.session; else if (id) sessions.push(delta.session);
          this.state.sessions = sessions;
          this.state.Sessions = sessions;
          if (id && id === this.currentSessionID()) {
            this.state.session = delta.session;
            this.state.Session = delta.session;
          }
          this.syncBrowserTabActivity();
          this.reportClientStateSoon();
        },
        applySessionsDelta(delta) {
          if (!delta) return;
          const normalized = this.normalizeSessionState({...this.sessionState, ...delta});
          if (delta.session) {
            const updated = delta.session;
            const id = this.sessionID(updated);
            const target = this.isQuickSession(updated) ? normalized.quick_chats : normalized.sessions;
            const other = this.isQuickSession(updated) ? normalized.sessions : normalized.quick_chats;
            const otherIndex = other.findIndex(item => this.sessionID(item) === id);
            if (otherIndex >= 0) other.splice(otherIndex, 1);
            const index = target.findIndex(item => this.sessionID(item) === id);
            if (index >= 0) target[index] = updated; else target.unshift(updated);
          }
          this.sessionState = normalized;
          this.state.sessions = normalized.sessions; this.state.Sessions = normalized.sessions;
          this.state.quick_chats = normalized.quick_chats; this.state.QuickChats = normalized.quick_chats;
          const deleted = String(delta.deleted_session_id || '').trim();
          if (deleted && deleted === this.currentSessionID()) {
            this.allowSessionURLSync = true;
            history.replaceState(null, '', '/');
            this.applyState({...this.state, session: null, Session: null, chats: [], Chats: [], active_chat_id: '', ActiveChatID: '', snapshot: {}, Snapshot: {}, snapshots: {}, Snapshots: {}, error: 'Quick Chat closed.'});
          }
          this.reportClientStateSoon();
        },
        applySelectionDelta(delta) {
          if (!delta) return;
          const id = String(delta.active_chat_id || delta.ActiveChatID || '').trim();
          if (!id) return;
          this.state.active_chat_id = id;
          this.state.ActiveChatID = id;
          const snapshots = this.state.snapshots || this.state.Snapshots || {};
          const snapshot = snapshots[id] || snapshots[String(id)];
          if (snapshot) { this.state.snapshot = snapshot; this.state.Snapshot = snapshot; }
          this.writeSelectedChat();
          this.reportClientStateSoon();
        },
        applyWorkspaceDelta(delta) {
          if (!delta) return;
          const sessionID = String(delta.session_id || delta.SessionID || '').trim();
          if (sessionID && sessionID !== this.currentSessionID()) return;
          const status = delta.workspace_status || delta.Workspace || delta.workspace;
          if (status === undefined) return;
          const root = String(status.project_root || status.ProjectRoot || '');
          if (root && root !== this.activeCheckoutRoot()) return;
          this.state.workspace_status = status;
          this.state.Workspace = status;
          this.reportClientStateSoon();
        },
        applyGitDelta(delta) {
          if (!delta) return;
          const sessionID = String(delta.session_id || delta.SessionID || '').trim();
          if (sessionID && sessionID !== this.currentSessionID()) return;
          const diff = delta.git_diff || delta.GitDiff || delta.diff || delta.Diff;
          if (diff === undefined) return;
          const root = String(diff.project_root || diff.ProjectRoot || '');
          if (root && root !== this.activeCheckoutRoot()) return;
          this.state.git_diff = diff;
          this.state.GitDiff = diff;
          this.reportClientStateSoon();
        },
        applyChatDelta(delta) {
          if (!delta) return;
          const id = String(delta.chat_id || delta.ChatID || delta.chat?.id || delta.chat?.ID || '').trim();
          if (!id) return;
          const active = id === this.activeChatID();
          const seq = active ? ++this.scrollRestoreSeq : this.scrollRestoreSeq;
          const scroll = active ? this.transcriptScrollState() : null;
          const snapshots = {...(this.state.snapshots || this.state.Snapshots || {})};
          const current = snapshots[id] || snapshots[String(id)] || {};
          const next = {...current};
          if (delta.chat) next.Chat = delta.chat;
          if (delta.approvals !== undefined) next.Approvals = delta.approvals;
          if (delta.pending_user_input !== undefined) next.PendingUserInput = delta.pending_user_input;
          if (delta.pending_input_calls !== undefined) next.PendingInputCalls = delta.pending_input_calls;
          if (delta.queue !== undefined) {
            const queue = Array.isArray(delta.queue) ? delta.queue : [];
            next.QueuedInputs = queue;
            next.queued_inputs = queue;
            next.queue = queue;
          }
          if (delta.exec_processes !== undefined) next.ExecProcesses = delta.exec_processes;
          if (delta.cron_jobs !== undefined) next.CronJobs = delta.cron_jobs;
          if (delta.context !== undefined) next.Context = delta.context;
          if (delta.token_usage !== undefined) next.TokenUsage = delta.token_usage;
          if (delta.status !== undefined) next.Status = delta.status;
          if (delta.status_text !== undefined) next.StatusText = delta.status_text;
          if (delta.retry !== undefined) next.Retry = delta.retry;
          if (delta.model_suggestion !== undefined) next.ModelSuggestion = delta.model_suggestion;
          if (delta.active !== undefined) next.Active = delta.active;
          if (delta.replace_timeline || delta.ReplaceTimeline) {
            const timeline = Array.isArray(delta.timeline || delta.Timeline) ? (delta.timeline || delta.Timeline) : [];
            const stored = this.storeTimeline(id, timeline);
            next.TimelineHasMore = timeline.length > stored.length;
            next.TimelineHasNewer = false;
            next.TimelineLoadedAll = timeline.length === stored.length;
            next.TimelineBefore = stored.length ? this.timelineItemID(stored[0]) : '';
            next.TimelineAfter = stored.length ? this.timelineItemID(stored[stored.length - 1]) : '';
          } else if (delta.item || delta.item_append) {
            const currentTimeline = this.timelineForChat(id, next);
            const itemID = delta.item ? this.timelineItemID(delta.item) : String(delta.item_append.item_id || '').trim();
            const itemLoaded = currentTimeline.some(item => this.timelineItemID(item) === itemID);
            const preserveScrolledBackTail = active && !scroll.stickToBottom && !itemLoaded;
            if (((!next.TimelineHasNewer && !next.timeline_has_newer) && !preserveScrolledBackTail) || itemLoaded) {
              const patched = delta.item
                ? this.patchTimelineItem(currentTimeline, delta.item)
                : this.patchTimelineItemAppend(currentTimeline, id, delta.item_append);
              if (!patched) {
                this.repairTimelineAfterDeltaMismatch(id);
              } else {
                const stored = this.storeTimeline(id, patched);
                if (patched.length > stored.length) next.TimelineHasMore = true;
                next.TimelineBefore = stored.length ? this.timelineItemID(stored[0]) : '';
                next.TimelineAfter = stored.length ? this.timelineItemID(stored[stored.length - 1]) : '';
              }
            } else {
              next.TimelineHasNewer = true;
              next.TimelineLoadedAll = false;
            }
          }
          snapshots[id] = next;
          snapshots[String(id)] = next;
          this.state.snapshots = snapshots;
          this.state.Snapshots = snapshots;
          const deltaSessionID = String(delta.chat?.session_id || delta.chat?.SessionID || next.Chat?.SessionID || next.chat?.session_id || '').trim();
          const currentSessionID = String(this.state.session?.id || this.state.session?.ID || '').trim();
          const currentSessionChat = !deltaSessionID || !currentSessionID || deltaSessionID === currentSessionID;
          if (currentSessionChat && delta.chat) this.patchChatList(delta.chat);
          if (currentSessionChat) this.patchChatStatus(delta);
          if (id === this.activeChatID()) {
            this.state.snapshot = next;
            this.state.Snapshot = next;
          }
          // A failed turn shows as a notice in the transcript and in the
          // banner above the composer; other chat errors get a toast, for
          // the chat on screen only.
          if (delta.error && id === this.activeChatID() && String(delta.status || '').toLowerCase() !== 'error') this.showToast(delta.error);
          this.syncInterruptArmed();
          if (active) {
            this.afterTranscriptDOMUpdate(() => {
              if (seq === this.scrollRestoreSeq) this.reconcileTranscriptScroll(scroll);
            });
          }
          this.reportClientStateSoon();
        },
        patchTimelineItem(timeline, item) {
          const out = Array.isArray(timeline) ? timeline.slice() : [];
          const id = item.id || item.ID || '';
          if (!id) throw new Error('timeline delta missing item id');
          const idx = out.findIndex(existing => {
            const existingID = existing.id || existing.ID || '';
            return existingID === id;
          });
          if (idx >= 0) {
            out[idx] = item;
            return out;
          }
          // Updates can arrive in the order items last changed rather than the
          // order they were created, so a new item goes where its seq puts it.
          const seq = Number(item.seq || item.Seq || 0);
          const after = seq > 0 ? out.findIndex(existing => Number(existing.seq || existing.Seq || 0) > seq) : -1;
          if (after >= 0) out.splice(after, 0, item); else out.push(item);
          return out;
        },
        patchTimelineItemAppend(timeline, chatID, append) {
          const itemID = String(append?.item_id || '').trim();
          if (!itemID) throw new Error('timeline append missing item id');
          const existing = (Array.isArray(timeline) ? timeline : []).find(item => this.timelineItemID(item) === itemID);
          const content = {...(existing?.content || {})};
          if (append.text) {
            const nextText = String(content.text || '') + append.text;
            if (Number(append.text_bytes || 0) > 0 && byteCount(nextText) !== Number(append.text_bytes)) return null;
            content.text = nextText;
          }
          if (append.reasoning) {
            const reasoning = {...(content.reasoning || {})};
            const nextReasoning = String(reasoning.text || '') + append.reasoning;
            if (Number(append.reasoning_bytes || 0) > 0 && byteCount(nextReasoning) !== Number(append.reasoning_bytes)) return null;
            reasoning.text = nextReasoning;
            content.reasoning = reasoning;
          }
          const item = {
            ...(existing || {}),
            id: itemID,
            chat_id: existing?.chat_id || chatID,
            seq: append.seq || existing?.seq || 0,
            kind: existing?.kind || 'assistant',
            content,
            created_at: append.created_at || existing?.created_at || '',
            updated_at: append.updated_at || existing?.updated_at || '',
          };
          return this.patchTimelineItem(timeline, item);
        },
        repairTimelineAfterDeltaMismatch(chatID) {
          const id = String(chatID || '').trim();
          if (!id || this.timelineRepairing[id]) return;
          this.timelineRepairing = {...this.timelineRepairing, [id]: true};
          this.rpc('load_timeline', {chat_id: id, limit: timelinePageSize})
            .then(page => this.mergeTimelinePage(page, {replace: true, scroll: id === this.activeChatID() ? this.transcriptScrollState() : null}))
            .catch(err => this.showToast(err.message))
            .finally(() => {
              const next = {...this.timelineRepairing};
              delete next[id];
              this.timelineRepairing = next;
            });
        },
        patchChatList(chat) {
          const id = this.chatID(chat);
          const chats = (this.state.chats || this.state.Chats || []).slice();
          const idx = chats.findIndex(existing => this.chatID(existing) === id);
          if (idx >= 0) chats[idx] = chat; else chats.push(chat);
          this.state.chats = chats;
          this.state.Chats = chats;
        },
        patchChatStatus(delta) {
          const id = delta.chat_id || delta.ChatID;
          const statuses = (this.state.chat_statuses || this.state.ChatStatuses || []).slice();
          const status = {
            chat_id: id,
            status: delta.status || 'idle',
            status_text: delta.status_text || '',
            busy: !!delta.active,
            pending_approvals: (delta.approvals || []).length,
            pending_user_input: Number(delta.pending_user_input || 0),
            last_error: delta.error || '',
          };
          const idx = statuses.findIndex(existing => (existing.chat_id || existing.ChatID) === id);
          if (idx >= 0) statuses[idx] = {...statuses[idx], ...status}; else statuses.push(status);
          this.state.chat_statuses = statuses;
          this.state.ChatStatuses = statuses;
          this.syncBrowserTabActivity();
        },
        rpc(method, params) {
          return this.rpcOn(this.ws, method, params).catch(err => {
            this.error = err.message; this.showToast(err.message);
            if (err.code === 'model_unavailable' && !this.showModels) this.openModelDialog();
            throw err;
          });
        },
        rpcOn(ws, method, params) {
          const id = this.nextID++;
          return new Promise((resolve, reject) => {
            if (!ws || ws.readyState !== WebSocket.OPEN) {
              reject(new Error('websocket is not connected'));
              return;
            }
            this.pending[id] = {resolve, reject};
            try {
              ws.send(JSON.stringify({id, method, params}));
            } catch (err) {
              delete this.pending[id];
              reject(err);
            }
          });
        },
        rejectPending(message) {
          const pending = this.pending;
          this.pending = {};
          Object.values(pending).forEach(p => p.reject(new Error(message)));
        },
        transcriptElement() {
          return this.$refs?.transcript || document.querySelector('.transcript');
        },
        onTranscriptScroll() {
          if (this.transcriptUserScrollActive && !this.transcriptProgrammaticScroll) {
            this.markTranscriptUserScrollIntent();
            this.updateTranscriptStickiness();
          }
          const el = this.transcriptElement();
          if (!el) return;
          if (el.scrollTop <= 96) this.loadOlderTimeline();
          if (this.transcriptBottomDistance(el) <= 96) this.loadNewerTimeline();
        },
        markTranscriptUserScrollIntent() {
          this.transcriptScrollOperation++;
          this.transcriptProgrammaticScroll = false;
          this.scrollRestoreSeq++;
          this.transcriptUserScrollActive = true;
          if (this.transcriptUserScrollTimer) clearTimeout(this.transcriptUserScrollTimer);
          this.transcriptUserScrollTimer = setTimeout(() => {
            this.transcriptUserScrollActive = false;
            this.transcriptUserScrollTimer = null;
          }, 1500);
        },
        onTranscriptWheel(event) {
          this.markTranscriptUserScrollIntent();
          if (event && Number(event.deltaY || 0) < 0) this.setTranscriptStickToBottom(false);
          requestAnimationFrame(() => this.updateTranscriptStickiness());
        },
        onTranscriptKeydown(event) {
          if (!event || event.defaultPrevented || event.isComposing) return;
          if (event.key === 'End') {
            event.preventDefault();
            this.scrollRestoreSeq++;
            this.scrollTranscriptToBottom();
            return;
          }
          if (event.key === 'Home') {
            event.preventDefault();
            this.scrollRestoreSeq++;
            this.setTranscriptStickToBottom(false);
            this.reconcileTranscriptScroll(null, {mode: 'top', top: 0});
            this.loadOlderTimeline();
            return;
          }
          const scrollKeys = ['ArrowUp', 'ArrowDown', 'PageUp', 'PageDown', ' '];
          if (!scrollKeys.includes(event.key)) return;
          this.markTranscriptUserScrollIntent();
          if (event.key === 'ArrowUp' || event.key === 'PageUp') this.setTranscriptStickToBottom(false);
          requestAnimationFrame(() => this.updateTranscriptStickiness());
        },
        transcriptBottomDistance(el = this.transcriptElement()) {
          if (!el) return 0;
          return el.scrollHeight - el.scrollTop - el.clientHeight;
        },
        transcriptNearBottom(el = this.transcriptElement()) {
          return this.transcriptBottomDistance(el) <= 48;
        },
        setTranscriptStickToBottom(value) {
          const next = !!value;
          if (this.transcriptStickToBottom !== next) {
            this.transcriptStickToBottom = next;
            this.reportClientStateSoon();
          }
          return next;
        },
        updateTranscriptStickiness() {
          const el = this.transcriptElement();
          if (!el) {
            this.setTranscriptStickToBottom(true);
            this.reportClientStateSoon();
            return true;
          }
          this.setTranscriptStickToBottom(this.transcriptNearBottom(el));
          return this.transcriptStickToBottom;
        },
        scrollTranscriptToBottom() {
          const el = this.transcriptElement();
          if (!el) return;
          this.transcriptUserScrollActive = false;
          if (this.transcriptUserScrollTimer) clearTimeout(this.transcriptUserScrollTimer);
          this.transcriptUserScrollTimer = null;
          this.scrollRestoreSeq++;
          this.setTranscriptStickToBottom(true);
          if (this.timelineHasNewer()) {
            this.loadLatestTimeline();
            return;
          }
          this.reconcileTranscriptScroll(null, {mode: 'bottom'});
        },
        timelineHasMore() {
          const snapshot = this.activeSnapshot();
          return !!(snapshot.TimelineHasMore || snapshot.timeline_has_more);
        },
        timelineHasNewer() {
          const snapshot = this.activeSnapshot();
          return !!(snapshot.TimelineHasNewer || snapshot.timeline_has_newer);
        },
        timelineBefore() {
          const snapshot = this.activeSnapshot();
          const explicit = String(snapshot.TimelineBefore || snapshot.timeline_before || '').trim();
          if (explicit) return explicit;
          const timeline = this.timeline();
          return timeline.length ? this.timelineItemID(timeline[0]) : '';
        },
        timelineAfter() {
          const snapshot = this.activeSnapshot();
          const explicit = String(snapshot.TimelineAfter || snapshot.timeline_after || '').trim();
          if (explicit) return explicit;
          const timeline = this.timeline();
          return timeline.length ? this.timelineItemID(timeline[timeline.length - 1]) : '';
        },
        timelineLoadingActive() {
          const id = this.activeChatID();
          return !!(id && this.timelineLoading[id]);
        },
        loadOlderTimeline() {
          const chatID = this.activeChatID();
          if (!chatID || this.timelineLoading[chatID] || !this.timelineHasMore()) return;
          const before = this.timelineBefore();
          if (!before) return;
          this.timelineLoading = {...this.timelineLoading, [chatID]: true};
          this.rpc('load_timeline', {chat_id: chatID, before, limit: timelinePageSize})
            .then(page => this.mergeTimelinePage(page, {prepend: true, scroll: this.transcriptScrollState()}))
            .catch(err => this.showToast(err.message))
            .finally(() => {
              const next = {...this.timelineLoading};
              delete next[chatID];
              this.timelineLoading = next;
            });
        },
        loadNewerTimeline() {
          const chatID = this.activeChatID();
          if (!chatID || this.timelineLoading[chatID] || !this.timelineHasNewer()) return;
          const after = this.timelineAfter();
          if (!after) return;
          this.timelineLoading = {...this.timelineLoading, [chatID]: true};
          this.rpc('load_timeline', {chat_id: chatID, after, limit: timelinePageSize})
            .then(page => this.mergeTimelinePage(page, {append: true, scroll: this.transcriptScrollState()}))
            .catch(err => this.showToast(err.message))
            .finally(() => {
              const next = {...this.timelineLoading};
              delete next[chatID];
              this.timelineLoading = next;
            });
        },
        loadLatestTimeline() {
          const chatID = this.activeChatID();
          if (!chatID || this.timelineLoading[chatID]) return;
          const seq = ++this.scrollRestoreSeq;
          this.setTranscriptStickToBottom(true);
          this.timelineLoading = {...this.timelineLoading, [chatID]: true};
          this.rpc('load_timeline', {chat_id: chatID, limit: timelinePageSize})
            .then(page => {
              if (seq !== this.scrollRestoreSeq) return;
              return this.mergeTimelinePage(page, {replace: true, scrollToBottom: true});
            })
            .catch(err => this.showToast(err.message))
            .finally(() => {
              const next = {...this.timelineLoading};
              delete next[chatID];
              this.timelineLoading = next;
            });
        },
        mergeTimelinePage(page, options = {}) {
          if (!page) return Promise.resolve();
          const chatID = String(page.chat_id || page.ChatID || '').trim();
          if (!chatID) return Promise.resolve();
          const items = page.items || page.Items || [];
          const snapshots = {...(this.state.snapshots || this.state.Snapshots || {})};
          const current = snapshots[chatID] || snapshots[String(chatID)] || {};
          const existing = this.timelineForChat(chatID, current);
          let timeline = [];
          let removedHead = false;
          if (options.replace) {
            timeline = items.slice();
          } else if (options.prepend) {
            const seen = new Set(items.map(item => this.timelineItemID(item)).filter(Boolean));
            timeline = items.concat(existing.filter(item => !seen.has(this.timelineItemID(item))));
          } else if (options.append) {
            const seen = new Set(existing.map(item => this.timelineItemID(item)).filter(Boolean));
            timeline = existing.concat(items.filter(item => !seen.has(this.timelineItemID(item))));
          } else {
            timeline = existing.slice();
            items.forEach(item => { timeline = this.patchTimelineItem(timeline, item); });
          }
          if (timeline.length > timelineMemoryWindowSize) {
            if (options.prepend) {
              timeline = timeline.slice(0, timelineMemoryWindowSize);
            } else {
              const removed = timeline.slice(0, timeline.length - timelineMemoryWindowSize);
              removedHead = removed.length > 0;
              timeline = timeline.slice(-timelineMemoryWindowSize);
            }
          }
          const pageHasMore = !!(page.has_more || page.HasMore);
          const pageHasNewer = !!(page.has_newer || page.HasNewer);
          const currentHasMore = !!(current.TimelineHasMore || current.timeline_has_more);
          const currentHasNewer = !!(current.TimelineHasNewer || current.timeline_has_newer);
          // A prepended page's "newer" items, and an appended page's "older"
          // items, are the ones already loaded; only trimming drops them.
          const hasMore = options.append ? (currentHasMore || removedHead) : pageHasMore;
          const hasNewer = options.prepend ? (currentHasNewer || existing.length + items.length > timeline.length) : pageHasNewer;
          const next = {
            ...current,
            TimelineHasMore: hasMore,
            TimelineHasNewer: hasNewer,
            TimelineLoadedAll: !hasMore && !hasNewer,
            TimelineBefore: String((timeline[0] && this.timelineItemID(timeline[0])) || '').trim(),
            TimelineAfter: String((timeline[timeline.length - 1] && this.timelineItemID(timeline[timeline.length - 1])) || '').trim(),
          };
          this.storeTimeline(chatID, timeline, options.prepend ? 'head' : 'tail');
          snapshots[chatID] = next;
          snapshots[String(chatID)] = next;
          this.state.snapshots = snapshots;
          this.state.Snapshots = snapshots;
          if (chatID === String(this.activeChatID())) {
            this.state.snapshot = next;
            this.state.Snapshot = next;
          }
          return new Promise(resolve => {
            this.afterTranscriptDOMUpdate(() => {
              try {
                const el = this.transcriptElement();
                if (!el) return;
                if (options.replace) {
                  if (options.scrollToBottom) {
                    this.setTranscriptStickToBottom(true);
                    this.reconcileTranscriptScroll(null, {mode: 'bottom'});
                  }
                  else this.reconcileTranscriptScroll(options.scroll);
                  return;
                }
                if (options.prepend || options.append) {
                  this.reconcileTranscriptScroll(options.scroll);
                }
              } finally {
                resolve();
              }
            });
          });
        },
        transcriptScrollState() {
          const el = this.transcriptElement();
          if (!el) return {el: null, top: 0, nearBottom: true, stickToBottom: true};
          const nearBottom = this.transcriptNearBottom(el);
          return {
            ...this.captureTranscriptScrollAnchor(),
            el,
            top: el.scrollTop,
            nearBottom,
            stickToBottom: !!this.transcriptStickToBottom,
          };
        },
        afterTranscriptDOMUpdate(fn) {
          this.transcriptDOMUpdateCallbacks.push(fn);
          if (this.transcriptDOMUpdateScheduled) return;
          this.transcriptDOMUpdateScheduled = true;
          this.$nextTick(() => {
            requestAnimationFrame(() => {
              const callbacks = this.transcriptDOMUpdateCallbacks.splice(0);
              this.transcriptDOMUpdateScheduled = false;
              this.observeLastTranscriptItem();
              callbacks.forEach(callback => callback());
            });
          });
        },
        observeTranscriptEnhancements() {
          const root = this.transcriptElement();
          if (!root || !window.MutationObserver) return;
          if (this.transcriptEnhancementObserver) this.transcriptEnhancementObserver.disconnect();
          this.transcriptEnhancementObserver = new MutationObserver(mutations => {
            if (addedNodesNeedTranscriptEnhancement(mutations)) this.scheduleTranscriptEnhancement();
          });
          this.transcriptEnhancementObserver.observe(root, {childList: true, subtree: true});
        },
        scheduleTranscriptEnhancement() {
          if (this.transcriptEnhancementFrame) return;
          this.transcriptEnhancementFrame = requestAnimationFrame(() => {
            this.transcriptEnhancementFrame = 0;
            const anchor = this.captureTranscriptScrollAnchor();
            Promise.resolve(this.enhanceTranscript()).then(() => {
              this.observeLastTranscriptItem();
              this.afterTranscriptDOMUpdate(() => this.reconcileTranscriptScroll(anchor));
            });
          });
        },
        captureTranscriptScrollAnchor() {
          const el = this.transcriptElement();
          const anchor = {
            seq: this.scrollRestoreSeq,
            stickToBottom: !!this.transcriptStickToBottom,
            itemID: '',
            offset: 0,
          };
          if (!el || anchor.stickToBottom) return anchor;
          const viewportTop = el.getBoundingClientRect().top;
          const rows = Array.from(el.querySelectorAll('.transcript-turn[data-timeline-item-id]'));
          const row = rows.find(candidate => candidate.getBoundingClientRect().top >= viewportTop) ||
            rows.find(candidate => candidate.getBoundingClientRect().bottom > viewportTop);
          if (!row) return anchor;
          anchor.itemID = String(row.dataset.timelineItemId || '').trim();
          anchor.offset = row.getBoundingClientRect().top - viewportTop;
          return anchor;
        },
        transcriptScrollAnchorTop(anchor) {
          const el = this.transcriptElement();
          if (!el || !anchor || anchor.stickToBottom || anchor.seq !== this.scrollRestoreSeq || this.transcriptStickToBottom) return null;
          const escapedID = window.CSS?.escape ? CSS.escape(anchor.itemID) : String(anchor.itemID || '').replace(/["\\]/g, '\\$&');
          const row = escapedID ? el.querySelector('.transcript-turn[data-timeline-item-id="' + escapedID + '"]') : null;
          if (!row) return null;
          const offset = row.getBoundingClientRect().top - el.getBoundingClientRect().top;
          const delta = offset - Number(anchor.offset || 0);
          return Math.abs(delta) >= 1 ? el.scrollTop + delta : el.scrollTop;
        },
        lastTranscriptItemElement() {
          const root = this.transcriptElement();
          if (!root) return null;
          const rows = root.querySelectorAll('.transcript-turn[data-timeline-item-id]');
          return rows.length ? rows[rows.length - 1] : null;
        },
        transcriptItemHeight(row) {
          if (!row) return 0;
          const rect = row.getBoundingClientRect();
          return Math.max(0, Math.ceil(rect.height));
        },
        observeLastTranscriptItem() {
          if (!window.ResizeObserver) return;
          const row = this.lastTranscriptItemElement();
          const itemID = row ? String(row.dataset.timelineItemId || '').trim() : '';
          if (row && row === this.transcriptObservedLastItemElement && itemID === this.transcriptObservedLastItemID) return;
          if (this.transcriptLastItemObserver) this.transcriptLastItemObserver.disconnect();
          this.transcriptLastItemObserver = null;
          this.transcriptObservedLastItemElement = row;
          this.transcriptObservedLastItemID = itemID;
          this.transcriptObservedLastItemHeight = this.transcriptItemHeight(row);
          if (!row || !itemID) return;
          this.transcriptLastItemObserver = new ResizeObserver(() => {
            const nextHeight = this.transcriptItemHeight(row);
            if (nextHeight === this.transcriptObservedLastItemHeight) return;
            this.transcriptObservedLastItemHeight = nextHeight;
            if (this.transcriptStickToBottom) this.reconcileTranscriptScroll(null, {mode: 'bottom'});
          });
          this.transcriptLastItemObserver.observe(row);
        },
        enhanceTranscript() {
          const root = this.transcriptElement();
          this.enhanceDisplayedMedia(root);
          return renderMermaidDiagrams(root, {configure: configureMermaid, onThrottled: delay => this.enhanceTranscriptLater(delay)}).then(() => this.enhanceDisplayedMedia(root));
        },
        enhanceTranscriptLater(delay) {
          if (this.transcriptEnhanceTimer) return;
          this.transcriptEnhanceTimer = setTimeout(() => {
            this.transcriptEnhanceTimer = null;
            this.scheduleTranscriptEnhancement();
          }, delay);
        },
        enhanceDisplayedMedia(root) {
          if (!root) return;
          root.querySelectorAll('pre:not([data-copy-enhanced])').forEach(pre => {
            pre.dataset.copyEnhanced = 'true';
            const wrapper = document.createElement('div');
            wrapper.className = 'copyable-mono';
            pre.parentNode.insertBefore(wrapper, pre);
            wrapper.appendChild(pre);
            const button = document.createElement('button');
            button.type = 'button';
            button.className = 'copy-output-button copy-output-overlay';
            button.title = 'Copy output';
            button.setAttribute('aria-label', 'Copy output');
            button.innerHTML = '<i class="bi bi-copy" aria-hidden="true"></i>';
            wrapper.appendChild(button);
          });
          root.querySelectorAll('.markdown-body img:not([data-lightbox-enhanced])').forEach(img => {
            img.dataset.lightboxEnhanced = 'true';
            const wrapper = document.createElement('span');
            wrapper.className = 'markdown-media-preview';
            img.parentNode.insertBefore(wrapper, img);
            wrapper.appendChild(img);
            const button = document.createElement('button');
            button.type = 'button';
            button.className = 'media-expand-button';
            button.title = 'Expand image';
            button.dataset.lightboxSrc = img.currentSrc || img.src || '';
            button.dataset.lightboxTitle = img.alt || 'Image preview';
            button.dataset.lightboxMeta = 'Drag to pan, pinch, wheel or buttons to zoom';
            button.innerHTML = '<i class="bi bi-arrows-angle-expand"></i>';
            wrapper.appendChild(button);
          });
          root.querySelectorAll('.markdown-body svg:not([data-lightbox-enhanced])').forEach(svg => {
            if (svg.closest('.mermaid-diagram')) return;
            svg.dataset.lightboxEnhanced = 'true';
            const wrapper = document.createElement('span');
            wrapper.className = 'markdown-media-preview markdown-svg-preview';
            svg.parentNode.insertBefore(wrapper, svg);
            wrapper.appendChild(svg);
            const button = document.createElement('button');
            button.type = 'button';
            button.className = 'media-expand-button';
            button.title = 'Expand SVG';
            button.dataset.lightboxSvg = svg.outerHTML;
            button.dataset.lightboxTitle = 'SVG preview';
            button.dataset.lightboxMeta = 'Drag to pan, pinch, wheel or buttons to zoom';
            button.innerHTML = '<i class="bi bi-arrows-angle-expand"></i>';
            wrapper.appendChild(button);
          });
        },
        reconcileTranscriptScroll(scroll, options = {}) {
          const el = this.transcriptElement();
          if (!el) return;
          const mode = options.mode || (this.transcriptStickToBottom || options.scrollToBottom || scroll?.stickToBottom ? 'bottom' : 'anchor');
          if (mode === 'anchor' && (!scroll || (scroll.seq !== undefined && scroll.seq !== this.scrollRestoreSeq))) return;
          let top;
          if (mode === 'bottom') {
            top = el.scrollHeight;
          } else if (mode === 'top') {
            top = Number(options.top || 0);
          } else {
            top = this.transcriptScrollAnchorTop(scroll);
            if (top === null) top = Number(scroll.top || 0);
          }
          const operation = ++this.transcriptScrollOperation;
          this.transcriptProgrammaticScroll = true;
          el.scrollTop = top;
          requestAnimationFrame(() => {
            if (operation !== this.transcriptScrollOperation) return;
            const current = this.transcriptElement();
            if (current && mode === 'bottom' && this.transcriptStickToBottom) current.scrollTop = current.scrollHeight;
            setTimeout(() => {
              if (operation === this.transcriptScrollOperation) this.transcriptProgrammaticScroll = false;
            }, 0);
          });
        },
        applyState(s, options = {}) {
          const seq = ++this.scrollRestoreSeq;
          const scroll = this.transcriptScrollState();
          const incomingSessionID = String(s?.session?.id || s?.session?.ID || s?.Session?.id || s?.Session?.ID || '').trim();
          const currentSessionID = String(this.state?.session?.id || this.state?.session?.ID || '').trim();
          if (incomingSessionID !== currentSessionID) this.clearTimelineCaches();
          this.state = this.cacheStateTimelines(s || {});
          this.applyScheduledJobs(this.state.scheduled_jobs);
          this.applyRunningProcesses(this.state.running_processes);
		  this.settingsHealth = this.state.settings_health || this.state.SettingsHealth || this.settingsHealth;
		  if (this.browserVoiceClient && (this.browserVoiceClient.options.sessionID !== this.currentSessionID() || this.browserVoiceClient.options.chatID !== String(this.activeChatID() || '').trim())) {
			this.stopBrowserVoice();
			this.browserVoice = {...this.browserVoice, open: false};
		  }
		  this.$nextTick(() => this.refreshVoiceChatPresence());
          this.syncBrowserTabActivity();
          this.hydratingSession = {active: false, id: '', title: '', error: ''};
          this.clearSwitchingChat();
          if (!this.restartNeeded()) {
            this.restartRequestPending = false;
            this.restartAcknowledged = false;
            this.restartHardRequested = false;
          }
          if (this.welcomeMode()) {
            this.sessionState = this.normalizeSessionState(this.state);
          }
          this.syncSessionURL();
          if (this.state.theme || this.state.Theme) this.theme = this.state.theme || this.state.Theme;
          this.applyTTSSettings(this.state.tts || this.state.TTS || null);
          this.restoreMilestoneExpansion();
          this.applyTheme(); this.error = this.state.error || '';
          this.syncInterruptArmed();
          if (!this.restoreSelectedChat()) this.writeSelectedChat();
          this.restoreComposerDraftForActiveChat();
          this.afterTranscriptDOMUpdate(() => {
            if (seq === this.scrollRestoreSeq) this.reconcileTranscriptScroll(scroll, options);
          });
          this.reportClientStateSoon();
        },
        selectionFromLocation() {
          const match = location.pathname.match(/^\/s\/([^/]+)(?:\/c\/([^/]+))?$/);
          return {
            sessionID: match ? decodeURIComponent(match[1]) : '',
            chatID: match && match[2] ? decodeURIComponent(match[2]) : '',
          };
        },
        sessionIDFromLocation() { return this.selectionFromLocation().sessionID; },
        chatIDFromLocation() { return this.selectionFromLocation().chatID; },
        currentSessionID() { return String(this.state.session?.id || this.state.session?.ID || '').trim(); },
        welcomeMode() { return !this.currentSessionID() && !this.hydratingSession.active; },
        hydratingSessionMode() { return !!this.hydratingSession.active; },
        sessionLoadedMode() { return !this.welcomeMode() && !this.hydratingSessionMode(); },
        quickChatMode() { return this.isQuickSession(this.currentSession()); },
        legacyVoiceSessionMode() { return this.isVoiceSession(this.currentSession()); },
        // chatCreatedForVoice marks a chat made as a voice conversation; any
        // chat can be talked to, which voiceChatMode covers while it is.
        chatCreatedForVoice() {
          const chat = this.activeChat();
          return this.legacyVoiceSessionMode() || this.activeChatRole() === 'voice' || String(chat.interaction_mode || chat.InteractionMode || '') === 'voice';
        },
        voiceChatMode() { return this.chatCreatedForVoice() || (!!this.talkChatID && this.talkChatID === String(this.activeChatID() || '')); },
        singleChatMode() { return this.quickChatMode() || this.legacyVoiceSessionMode(); },
        workspaceSessionMode() { return !this.singleChatMode(); },
        switchingChatMode() { return !!this.switchingChat.active; },
        welcomeMessage() { return this.state.error || this.state.Error || ''; },
        sessionURL(id) {
          const session = String(id || '').trim();
          return session ? '/s/' + encodeURIComponent(session) : '/';
        },
        sessionFilesURL(id) {
          const session = String(id || this.currentSessionID() || '').trim();
          if (!session) return '';
          const chat = String(this.activeChatID() || '').trim();
          return this.sessionURL(session) + '/files' + (chat ? '?chat=' + encodeURIComponent(chat) : '');
        },
        sessionBoardURL(id) {
          const session = String(id || this.currentSessionID() || '').trim();
          if (!session) return '';
          const chat = String(this.activeChatID() || '').trim();
          return this.sessionURL(session) + '/board' + (chat ? '?chat=' + encodeURIComponent(chat) : '');
        },
        openSessionBoard() {
          this.openURLInNewTab(this.sessionBoardURL());
        },
        openSessionFiles() {
          this.openURLInNewTab(this.sessionFilesURL());
        },
        chatURL(chatID, sessionID) {
          const session = String(sessionID || this.currentSessionID() || '').trim();
          const chat = String(chatID || '').trim();
          if (!session) return '/';
          return chat ? this.sessionURL(session) + '/c/' + encodeURIComponent(chat) : this.sessionURL(session);
        },
        shouldOpenInNewTab(ev) {
          return !!(ev && (ev.ctrlKey || ev.metaKey || ev.button === 1));
        },
        openURLInNewTab(url) {
          if (!url) return;
          window.open(url, '_blank', 'noopener');
        },
        syncSessionURL() {
          const id = this.currentSessionID();
          if (!id) {
            if (/^\/s\/[^/]+(?:\/c\/[^/]+)?$/.test(location.pathname)) history.replaceState(null, '', '/');
            this.allowSessionURLSync = false;
            return;
          }
          const target = this.chatURL(this.activeChatID(), id);
          if (location.pathname === target) {
            this.allowSessionURLSync = false;
            return;
          }
          if (location.pathname === '/' || this.allowSessionURLSync) history.replaceState(null, '', target);
          this.allowSessionURLSync = false;
        },
        syncActiveChatURL() {
          const session = this.currentSessionID();
          const chat = String(this.activeChatID() || '').trim();
          if (!session || !chat) return;
          const current = this.selectionFromLocation();
          if (current.sessionID && current.sessionID !== session) return;
          const target = this.chatURL(chat, session);
          if (location.pathname !== target) history.replaceState(null, '', target);
        },
        selectedChatPreferenceName() { return 'selectedChat.' + encodeURIComponent(this.currentSessionID()); },
        milestoneExpansionPreferenceName() {
          const session = encodeURIComponent(this.currentSessionID());
          return 'expandedMilestones.' + session;
        },
        restoreMilestoneExpansion() {
          this.expandedMilestones = readJSONPreference(this.milestoneExpansionPreferenceName(), {});
        },
        writeMilestoneExpansion() {
          writeJSONPreference(this.milestoneExpansionPreferenceName(), this.expandedMilestones || {});
        },
        activeChatID() { return this.state.active_chat_id || this.state.ActiveChatID || 0; },
        writeSelectedChat() { const id = this.activeChatID(); if (id) writeTabPreference(this.selectedChatPreferenceName(), id); },
        composerDraftPreferenceName() {
          const session = encodeURIComponent(this.currentSessionID());
          const chat = encodeURIComponent(this.activeChatID() || '');
          if (!chat) return '';
          return 'composerDraft.' + session + '.' + chat;
        },
        restoreComposerDraftForActiveChat() {
          const key = this.composerDraftPreferenceName();
          if (!key || key === this.activeComposerDraftKey) return;
          this.activeComposerDraftKey = key;
          const saved = readJSONPreference(key, {});
          this.draft = String(saved.draft || '');
          this.composerAttachments = Array.isArray(saved.attachments) ? saved.attachments : [];
          this.clearCompletions();
          this.$nextTick(() => this.resizeComposer());
        },
        focusComposerAfterInitialLoad() {
          if (this.composerInitialFocusDone) return;
          if (this.welcomeMode()) return;
          this.composerInitialFocusDone = true;
          this.$nextTick(() => {
            const el = this.$refs.composerInput;
            if (!el || document.activeElement === el) return;
            el.focus();
            const pos = String(this.draft || '').length;
            try { el.setSelectionRange(pos, pos); } catch (_) {}
            this.reportClientStateSoon();
          });
        },
        writeComposerDraftPayload(draft, attachments) {
          const key = this.composerDraftPreferenceName();
          if (!key) return;
          const text = String(draft || '');
          const files = Array.isArray(attachments) ? attachments : [];
          if (!text && files.length === 0) {
            removePreference(key);
            return;
          }
          writeJSONPreference(key, {draft: text, attachments: files});
        },
        writeComposerDraft() {
          if (this.preserveComposerDraftDuringSend) return;
          this.writeComposerDraftPayload(this.draft, this.composerAttachments);
        },
        clearComposerDraftStorage() {
          const key = this.composerDraftPreferenceName();
          if (key) removePreference(key);
        },
        restoreSelectedChat() {
          if (this.restoreChatAttempted) return false;
          if (this.chatIDFromLocation()) { this.restoreChatAttempted = true; return false; }
          const raw = readTabPreference(this.selectedChatPreferenceName(), '');
          const id = String(raw || '').trim();
          if (!id) { this.restoreChatAttempted = true; return false; }
          const exists = (this.state.chats || this.state.Chats || []).some(chat => this.chatID(chat) === id);
          this.restoreChatAttempted = true;
          if (!exists || id === this.activeChatID()) return false;
          this.rpc('switch_chat', {chat_id: id}).then(s => {
            this.applyState(s, {scrollToBottom: true});
            this.writeSelectedChat();
            this.syncActiveChatURL();
          });
          return true;
        },
        activeSnapshot() {
          const id = this.activeChatID();
          const snapshots = this.state.snapshots || this.state.Snapshots || {};
          return snapshots[id] || snapshots[String(id)] || this.state.snapshot || this.state.Snapshot || {};
        },
        timeline() {
          const id = String(this.activeChatID() || '');
          return this.timelineForChat(id, this.activeSnapshot());
        },
        userInputQuestions() {
          const snapshot = this.activeSnapshot();
          let calls = snapshot.PendingInputCalls || snapshot.pending_input_calls;
          if (!Array.isArray(calls)) {
            const timeline = this.timeline();
            calls = [];
            for (let idx = timeline.length - 1; idx >= 0; idx--) {
              const item = timeline[idx] || {};
              if (String(item.kind || item.Kind || '').toLowerCase() !== 'assistant') continue;
              const content = item.content || item.Content || {};
              const tools = content.tools || content.Tools || [];
              calls = tools.filter(tool => String(tool.tool || tool.Tool || '') === 'request_user_input' && toolStatus(tool) === 'awaiting_input');
              break;
            }
          }
          const questions = [];
          for (const call of calls) {
            const toolCallID = this.toolCallID(call);
            let raw = firstValue(toolArgs(call), ['questions', 'Questions']);
            if (typeof raw === 'string') {
              try { raw = JSON.parse(raw); } catch (_) { raw = []; }
            }
            if (!Array.isArray(raw)) continue;
            for (const question of raw) {
              const id = String(question?.id || question?.ID || '').trim();
              if (!toolCallID || !id) continue;
              questions.push({
                toolCallID,
                id,
                header: String(question.header || question.Header || 'Question'),
                question: String(question.question || question.Question || ''),
                options: Array.isArray(question.options || question.Options) ? (question.options || question.Options) : [],
              });
            }
          }
          const batchKey = questions.map(question => question.toolCallID + ':' + question.id).join('|');
          if (batchKey !== this.userInputModal.batchKey) {
            this.userInputModal = {batchKey, index: 0, answers: {}, busy: false, error: ''};
          }
          return questions;
        },
        currentUserInputQuestion() {
          const questions = this.userInputQuestions();
          if (!questions.length) return null;
          const index = Math.max(0, Math.min(Number(this.userInputModal.index || 0), questions.length - 1));
          return questions[index];
        },
        userInputAnswerKey(question) {
          return question ? question.toolCallID + '\u0000' + question.id : '';
        },
        userInputAnswer(question) {
          return this.userInputModal.answers[this.userInputAnswerKey(question)] || {selected: '', comment: ''};
        },
        updateUserInputAnswer(patch) {
          const question = this.currentUserInputQuestion();
          if (!question) return;
          const key = this.userInputAnswerKey(question);
          const current = this.userInputAnswer(question);
          this.userInputModal.answers = {...this.userInputModal.answers, [key]: {...current, ...patch}};
          this.userInputModal.error = '';
        },
        selectUserInputOption(label) {
          this.updateUserInputAnswer({selected: String(label || '')});
        },
        setUserInputComment(comment) {
          this.updateUserInputAnswer({comment: String(comment || '')});
        },
        userInputQuestionAnswered(question) {
          const answer = this.userInputAnswer(question);
          return !!String(answer.selected || '').trim() || !!String(answer.comment || '').trim();
        },
        userInputCanSubmit() {
          const questions = this.userInputQuestions();
          return questions.length > 0 && questions.every(question => this.userInputQuestionAnswered(question));
        },
        previousUserInputQuestion() {
          this.userInputModal.index = Math.max(0, Number(this.userInputModal.index || 0) - 1);
        },
        nextUserInputQuestion() {
          const questions = this.userInputQuestions();
          if (!this.userInputQuestionAnswered(this.currentUserInputQuestion())) return;
          this.userInputModal.index = Math.min(questions.length - 1, Number(this.userInputModal.index || 0) + 1);
        },
        submitUserInput() {
          const questions = this.userInputQuestions();
          if (!questions.length || !this.userInputCanSubmit() || this.userInputModal.busy) return;
          const answers = questions.map(question => {
            const answer = this.userInputAnswer(question);
            return {tool_call_id: question.toolCallID, question_id: question.id, selected: String(answer.selected || '').trim(), comment: String(answer.comment || '').trim()};
          });
          this.userInputModal.busy = true;
          this.userInputModal.error = '';
          this.rpc('submit_user_input', {answers}).catch(err => {
            this.userInputModal.error = err.message || 'Could not submit answers';
          }).finally(() => {
            this.userInputModal.busy = false;
          });
        },
        timelineForChat(chatID, snapshot = {}) {
          const id = String(chatID || snapshot?.Chat?.ID || snapshot?.Chat?.id || snapshot?.chat?.id || snapshot?.chat?.ID || '').trim();
          if (id && timelineStore.has(id)) {
            const cached = timelineStore.get(id);
            timelineStore.delete(id);
            timelineStore.set(id, cached);
            return cached;
          }
          const timeline = snapshot?.Timeline || snapshot?.timeline || [];
          return Array.isArray(timeline) ? timeline : [];
        },
        storeTimeline(chatID, timeline, keep = 'tail') {
          const id = String(chatID || '').trim();
          if (!id || !Array.isArray(timeline)) return [];
          const stored = timeline.length <= timelineMemoryWindowSize
            ? timeline.slice()
            : keep === 'head' ? timeline.slice(0, timelineMemoryWindowSize) : timeline.slice(-timelineMemoryWindowSize);
          const retained = new Set(stored.map(item => this.timelineItemID(item)).filter(Boolean));
          const prior = timelineStore.get(id) || [];
          const removed = prior.concat(timeline).map(item => this.timelineItemID(item)).filter(itemID => itemID && !retained.has(itemID));
          if (removed.length > 0) {
            const reasoning = {...(this.reasoningViews || {})};
            removed.forEach(itemID => { delete reasoning[itemID]; });
            this.reasoningViews = reasoning;
          }
          timelineStore.delete(id);
          timelineStore.set(id, stored);
          while (timelineStore.size > timelineCachedChatLimit) {
            const oldest = timelineStore.keys().next().value;
            if (!oldest) break;
            this.dropTimelineCache(oldest);
          }
          return stored;
        },
        dropTimelineCache(chatID) {
          const id = String(chatID || '').trim();
          if (!id) return;
          const items = timelineStore.get(id) || [];
          timelineStore.delete(id);
          if (items.length > 0) {
            const reasoning = {...(this.reasoningViews || {})};
            items.forEach(item => { delete reasoning[this.timelineItemID(item)]; });
            this.reasoningViews = reasoning;
          }
        },
        clearTimelineCaches() {
          timelineStore.clear();
          this.reasoningViews = {};
        },
        stripSnapshotTimeline(chatID, snapshot) {
          if (!snapshot || typeof snapshot !== 'object') return snapshot;
          const timeline = snapshot.Timeline || snapshot.timeline;
          if (!Array.isArray(timeline)) return snapshot;
          this.storeTimeline(chatID || snapshot.Chat?.ID || snapshot.Chat?.id || snapshot.chat?.ID || snapshot.chat?.id, timeline);
          const next = {...snapshot};
          delete next.Timeline;
          delete next.timeline;
          return next;
        },
        cacheStateTimelines(state) {
          if (!state || typeof state !== 'object') return state || {};
          const next = {...state};
          const activeID = String(next.active_chat_id || next.ActiveChatID || '').trim();
          if (next.snapshot || next.Snapshot) {
            const snapshot = this.stripSnapshotTimeline(activeID, next.snapshot || next.Snapshot);
            next.snapshot = snapshot;
            next.Snapshot = snapshot;
          }
          const snapshots = next.snapshots || next.Snapshots;
          if (snapshots && typeof snapshots === 'object') {
            const cached = {};
            Object.entries(snapshots).forEach(([chatID, snapshot]) => {
              cached[chatID] = this.stripSnapshotTimeline(chatID, snapshot);
            });
            next.snapshots = cached;
            next.Snapshots = cached;
          }
          const chats = next.chats || next.Chats;
          if (Array.isArray(chats)) {
            const valid = new Set(chats.map(chat => String(chat.id || chat.ID || '')).filter(Boolean));
            for (const chatID of Array.from(timelineStore.keys())) {
              if (!valid.has(chatID)) this.dropTimelineCache(chatID);
            }
          }
          return next;
        },
        renderedTimeline() {
          return this.timeline();
        },
        timelineRenderWindowBounds(timeline = this.timeline()) {
          const chatID = String(this.activeChatID() || '');
          const length = Array.isArray(timeline) ? timeline.length : 0;
          return {chatID, start: 0, end: length, overscan: 0};
        },
        approvals() { const snapshot = this.activeSnapshot(); return snapshot.Approvals || snapshot.approvals || []; },
        allExecProcesses() {
          const snapshot = this.activeSnapshot();
          const processes = snapshot.ExecProcesses || snapshot.exec_processes || [];
          return Array.isArray(processes) ? processes : [];
        },
        execProcessCount() { return this.allExecProcesses().length; },
        cronJobs() {
          const jobs = this.activeSnapshot().CronJobs;
          return Array.isArray(jobs) ? jobs : [];
        },
        cronJobNextRun(job) {
          const next = new Date(job?.next_run_at || '');
          if (isNaN(next.getTime())) return '';
          const sameDay = next.toDateString() === new Date().toDateString();
          const time = next.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'});
          return sameDay ? time : next.toLocaleDateString([], {weekday: 'short', month: 'short', day: 'numeric'}) + ' ' + time;
        },
        cronJobTooltip(job) {
          const kind = job?.recurring ? 'Recurring' : 'One-shot';
          return kind + ' job ' + (job?.id || '') + ' (' + (job?.cron || '') + '), next run ' + this.cronJobNextRun(job) + '\n\n' + (job?.prompt || '');
        },
        // revealList keeps a row that drops out of a sidebar list for a moment,
        // in its old place, so x-reveal="revealOf(...)" can fold it away; rows
        // that turn up later fold open. A new scope (another chat or session)
        // starts over without animating.
        revealList(name, scope, items, keyOf) {
          void this.revealExpired;
          let list = revealLists.get(name);
          if (!list || list.scope !== scope) {
            for (const gone of list?.gone.values() || []) clearTimeout(gone.timer);
            list = {scope, last: null, state: new Map(), gone: new Map()};
            revealLists.set(name, list);
          }
          let changed = false;
          const keys = new Set(items.map(keyOf));
          for (const item of items) {
            const key = keyOf(item);
            const gone = list.gone.get(key);
            if (gone) {
              clearTimeout(gone.timer);
              list.gone.delete(key);
            }
            if (list.last && list.state.get(key) !== true && list.state.get(key) !== 'enter') {
              list.state.set(key, 'enter');
              changed = true;
            } else if (!list.state.has(key)) {
              list.state.set(key, true);
            }
          }
          (list.last || []).forEach((item, index) => {
            const key = keyOf(item);
            if (keys.has(key) || list.gone.has(key)) return;
            const timer = setTimeout(() => {
              list.gone.delete(key);
              list.state.delete(key);
              list.last = list.last.filter(row => keyOf(row) !== key);
              this.revealExpired++;
            }, revealLeaveMS);
            list.gone.set(key, {item, index, timer});
            list.state.set(key, false);
            changed = true;
          });
          const rows = items.slice();
          for (const gone of [...list.gone.values()].sort((a, b) => a.index - b.index)) rows.splice(Math.min(gone.index, rows.length), 0, gone.item);
          list.last = rows;
          if (changed) queueMicrotask(() => this.revealTick++);
          return rows;
        },
        revealOf(name, key) {
          void this.revealTick;
          const state = revealLists.get(name)?.state.get(key);
          return state === undefined ? true : state;
        },
        // activityItems lists what is live in the active chat right now, in one
        // shape for the sidebar: its processes (running, or ended in the last
        // half minute), the browser tabs it owns and its scheduled prompts.
        activityItems() {
          const now = this.activityNow;
          const items = [];
          for (const process of this.allExecProcesses()) {
            if (this.execProcessRecent(process, now)) items.push(this.processActivity(process, now));
          }
          for (const tab of this.browserOwnedTabs()) items.push(this.tabActivity(tab, now));
          for (const job of this.cronJobs()) items.push(this.jobActivity(job, now));
          return items;
        },
        execProcessRecent(process, now) {
          if (this.execProcessState(process) === 'running') return true;
          const ended = Date.parse(process?.ended_at || '');
          return !isNaN(ended) && now - ended < 30 * 1000;
        },
        // execProcessElapsed is how long a process has run so far, or ran.
        execProcessElapsed(process, now) {
          const started = Date.parse(process?.started_at || '');
          const ended = Date.parse(process?.ended_at || '');
          if (isNaN(started)) return NaN;
          return (this.execProcessState(process) === 'running' || isNaN(ended) ? now : ended) - started;
        },
        processActivity(process, now) {
          const command = this.execProcessCommand(process);
          const label = String(process?.label || '').trim();
          const running = this.execProcessState(process) === 'running';
          const elapsed = activityDuration(this.execProcessElapsed(process, now));
          return {
            key: 'process:' + this.execProcessID(process), kind: 'process', ref: process,
            icon: 'bi-terminal', title: label || command || this.execProcessID(process),
            subtitle: label ? command : '',
            time: elapsed && !running ? 'took ' + elapsed : elapsed, timeTitle: running ? 'Running for' : 'Finished,',
            status: this.processActivityStatus(process),
          };
        },
        processActivityStatus(process) {
          const state = this.execProcessState(process);
          const code = this.execProcessExitCode(process);
          if (state === 'running') return {spin: true, cls: 'text-primary', label: 'Running'};
          if (state === 'terminated') return {icon: 'bi-stop-circle-fill', cls: 'text-warning', label: 'Stopped'};
          if (state === 'lost') return {icon: 'bi-question-circle-fill', cls: 'text-secondary', label: 'Lost track of it'};
          if (state === 'failed' || (code !== '' && code !== '0')) return {icon: 'bi-x-circle-fill', cls: 'text-danger', label: code !== '' ? 'Exited with code ' + code : 'Failed'};
          return {icon: 'bi-check-circle-fill', cls: 'text-success', label: 'Finished'};
        },
        tabActivity(tab, now) {
          const opened = Date.parse(tab?.opened_at || '');
          let host = '';
          try { host = tab?.url ? new URL(tab.url).host : ''; } catch (err) { host = tab?.url || ''; }
          return {
            key: 'tab:' + tab.id, kind: 'tab', ref: tab,
            // A tab in the user's own Chrome says so: the agent is using their logins.
            icon: 'bi-globe2', title: tab?.title || tab?.url || 'New tab', subtitle: tab?.browser === 'user_chrome' ? 'In your Chrome' + (host ? ' · ' + host : '') : tab?.browser === 'obscura' ? 'In Obscura' + (host ? ' · ' + host : '') : host,
            time: activityDuration(isNaN(opened) ? NaN : now - opened), timeTitle: 'Open for',
            status: tab?.selected ? {icon: 'bi-eye-fill', cls: 'text-primary', label: 'Current tab'} : {icon: 'bi-dot', cls: 'text-secondary', label: 'Background tab'},
          };
        },
        jobActivity(job, now) {
          const next = Date.parse(job?.next_run_at || '');
          return {
            key: 'job:' + job.id, kind: 'job', ref: job,
            icon: job?.recurring ? 'bi-arrow-repeat' : 'bi-alarm', title: job?.description || job?.prompt || job?.id || 'Scheduled prompt',
            subtitle: (job?.recurring ? 'Repeats · ' : 'Once · ') + this.cronJobNextRun(job),
            time: isNaN(next) ? '' : 'in ' + activityDuration(Math.max(0, next - now)), timeTitle: 'Next run',
            status: {icon: 'bi-clock', cls: 'text-secondary', label: job?.recurring ? 'Recurring' : 'One-shot'},
          };
        },
        openActivity(item) {
          if (item?.kind === 'process') this.openExecProcessConsole(item.ref);
          else if (item?.kind === 'tab') this.openBrowserPreview(item.ref);
          else if (item?.kind === 'job') this.cronJobModal = {open: true, jobID: String(item.ref?.id || '')};
        },
        cronJobModalJob() { return this.cronJobs().find(job => String(job?.id || '') === this.cronJobModal.jobID) || null; },
        closeCronJobModal() { this.cronJobModal = {open: false, jobID: ''}; },
        cronJobModalMeta() {
          const job = this.cronJobModalJob();
          if (!job) return [];
          const when = value => { const date = new Date(value || ''); return isNaN(date.getTime()) ? '' : date.toLocaleString(); };
          return [
            {label: 'schedule', value: (job.recurring ? 'Recurring' : 'One-shot') + ' · ' + (job.cron || '')},
            {label: 'next run', value: when(job.next_run_at)},
            {label: 'last run', value: when(job.last_fired_at)},
            {label: 'created', value: when(job.created_at)},
            {label: 'job id', value: job.id || ''},
          ].filter(row => row.value);
        },
        deleteCronJob(job) {
          const jobID = String(job?.id || '').trim();
          if (!jobID) return;
          this.rpc('delete_cron_job', {chat_id: this.activeChatID(), job_id: jobID}).then(() => {
            if (this.cronJobModal.jobID === jobID) this.closeCronJobModal();
          }).catch(err => this.showToast(err.message || 'delete cron job failed'));
        },
        runningExecProcessCount() { return this.allExecProcesses().filter(process => this.execProcessState(process) === 'running').length; },
        activeQueue() { const snapshot = this.activeSnapshot(); return snapshot.QueuedInputs || snapshot.queued_inputs || snapshot.queue || []; },
        timelineItemID(item) { return String(item?.id || item?.ID || '').trim(); },
        timelineItemActionLabel(item) {
          const kind = String(item?.kind || item?.Kind || item?.content?.kind || '').trim();
          const time = this.formatItemTime(item);
          return [kind || 'item', time].filter(Boolean).join(' at ');
        },
        timelineItemActionAvailable(item) {
          return !!this.timelineItemID(item);
        },
        openTimelineRollback(item) {
          const itemID = this.timelineItemID(item);
          if (!itemID) return;
          this.timelineAction = {open: true, mode: 'rollback', itemID, itemLabel: this.timelineItemActionLabel(item), forkTitle: '', busy: false, error: ''};
        },
        openTimelineFork(item) {
          const itemID = this.timelineItemID(item);
          if (!itemID) return;
          const chat = this.activeChat();
          const title = String(chat?.Title || chat?.title || 'Chat').trim() || 'Chat';
          this.timelineAction = {open: true, mode: 'fork', itemID, itemLabel: this.timelineItemActionLabel(item), forkTitle: title + ' - fork', busy: false, error: ''};
          this.$nextTick(() => {
            const el = this.$refs.timelineForkTitle;
            if (el) {
              el.focus();
              el.select();
            }
          });
        },
        closeTimelineAction() {
          if (this.timelineAction.busy) return;
          this.timelineAction = {open: false, mode: '', itemID: '', itemLabel: '', forkTitle: '', busy: false, error: ''};
        },
        saveTimelineAction() {
          if (!this.timelineAction.open || this.timelineAction.busy) return;
          const chatID = this.activeChatID();
          const itemID = String(this.timelineAction.itemID || '').trim();
          if (!chatID || !itemID) return;
          const mode = this.timelineAction.mode;
          this.timelineAction.busy = true;
          this.timelineAction.error = '';
          if (mode === 'rollback') {
            this.rpc('rollback_chat', {chat_id: chatID, anchor_item_id: itemID}).then(s => {
              this.applyState(s, {scrollToBottom: true});
              this.timelineAction.busy = false;
              this.closeTimelineAction();
            }).catch(err => {
              this.timelineAction.busy = false;
              this.timelineAction.error = err.message || 'rollback failed';
            });
            return;
          }
          if (mode === 'fork') {
            const title = String(this.timelineAction.forkTitle || '').trim();
            if (!title) {
              this.timelineAction.busy = false;
              this.timelineAction.error = 'Chat name is required.';
              return;
            }
            this.rpc('fork_chat', {chat_id: chatID, anchor_item_id: itemID, title}).then(s => {
              this.applyState(s, {scrollToBottom: true});
              this.writeSelectedChat();
              this.syncActiveChatURL();
              this.timelineAction.busy = false;
              this.closeTimelineAction();
            }).catch(err => {
              this.timelineAction.busy = false;
              this.timelineAction.error = err.message || 'fork failed';
            });
          }
        },
        itemTimestamp(item) {
          return String(item?.created_at || item?.CreatedAt || item?.createdAt || item?.timestamp || '').trim();
        },
        formatItemTime(item) {
          const raw = this.itemTimestamp(item);
          if (!raw) return '';
          const date = new Date(raw);
          if (Number.isNaN(date.getTime())) return '';
          const pad = value => String(value).padStart(2, '0');
          return pad(date.getHours()) + ':' + pad(date.getMinutes()) + ':' + pad(date.getSeconds());
        },
        assistantPerformance(item) {
          const content = item?.content || item?.Content || {};
          return content.performance || content.Performance || null;
        },
        performanceField(performance, pascal, snake) {
          return Number((performance && (performance[pascal] ?? performance[snake])) || 0);
        },
        formatPerformanceDuration(milliseconds) {
          const value = Number(milliseconds || 0);
          if (!Number.isFinite(value) || value <= 0) return '';
          if (value < 1000) return Math.round(value) + 'ms';
          return (value / 1000).toFixed(value < 10000 ? 1 : 0).replace(/\.0$/, '') + 's';
        },
        formatPerformanceRate(rate) {
          const value = Number(rate || 0);
          if (!Number.isFinite(value) || value <= 0) return '';
          return (value >= 100 ? String(Math.round(value)) : value.toFixed(1).replace(/\.0$/, ''));
        },
        formatCachePercent(percent) {
          const value = Number(percent);
          if (!Number.isFinite(value)) return '';
          return (Math.round(value * 10) / 10).toFixed(1).replace(/\.0$/, '');
        },
        assistantPerformanceValues(item) {
          const performance = this.assistantPerformance(item);
          if (!performance) return null;
          const cached = this.performanceField(performance, 'CachedPromptTokens', 'cached_prompt_tokens');
          const processed = this.performanceField(performance, 'ProcessedPromptTokens', 'processed_prompt_tokens');
          const promptTotal = cached + processed;
          return {
            ttfr: this.performanceField(performance, 'TimeToFirstResponseMS', 'time_to_first_response_ms'),
            cached,
            processed,
            cachePercent: promptTotal > 0 ? cached * 100 / promptTotal : null,
            promptRate: this.performanceField(performance, 'PromptTokensPerSecond', 'prompt_tokens_per_second'),
            generationRate: this.performanceField(performance, 'GenerationTokensPerSecond', 'generation_tokens_per_second'),
            generated: this.performanceField(performance, 'GeneratedTokens', 'generated_tokens'),
          };
        },
        // timelineIndexOf finds an item's place in the rendered timeline.
        timelineIndexOf(item) {
          const list = this.renderedTimeline();
          const id = this.timelineItemID(item);
          if (!Array.isArray(list) || !id) return -1;
          let index = timelineIndexCache.get(list);
          if (!index || index.size !== list.length || this.timelineItemID(list[index.get(id)]) !== id) {
            index = new Map(list.map((entry, i) => [this.timelineItemID(entry), i]));
            timelineIndexCache.set(list, index);
          }
          return index.has(id) ? index.get(id) : -1;
        },
        // An agent turn is a run of assistant items with nothing between them.
        // Only its first item shows the agent header; the rest continue it.
        // assistantRunStart reports whether an assistant item begins a turn of
        // its own. Koder's notifications between two assistant items are rows
        // inside the turn, so they do not end it.
        assistantRunStart(item) {
          const items = this.renderedTimeline();
          for (let i = this.timelineIndexOf(item) - 1; i >= 0; i--) {
            if (items[i]?.kind === 'user' && execNotice(items[i])) continue;
            return items[i]?.kind !== 'assistant';
          }
          return true;
        },
        // turnStart reports whether an item starts a new speaker's turn, which
        // the transcript sets apart with a header and more space.
        turnStart(item) {
          if (item.kind === 'assistant') return this.assistantRunStart(item);
          if (item.kind === 'user') return !execNotice(item);
          return true;
        },
        assistantRunItems(item) {
          const list = this.renderedTimeline();
          const i = this.timelineIndexOf(item);
          if (i < 0) return item ? [item] : [];
          const run = [];
          for (let j = i; j < list.length && list[j]?.kind === 'assistant'; j++) run.push(list[j]);
          return run;
        },
        openTurnDetails(item) {
          this.turnDetails = {open: true, itemID: this.timelineItemID(item)};
        },
        closeTurnDetails() {
          this.turnDetails = {open: false, itemID: ''};
        },
        turnDetailsItems() {
          if (!this.turnDetails.open) return [];
          const item = this.renderedTimeline().find(entry => this.timelineItemID(entry) === this.turnDetails.itemID);
          return item ? this.assistantRunItems(item) : [];
        },
        // turnStepSummary names one step in the turn popup: its first line of
        // text, or the tools it called.
        turnStepSummary(step) {
          const text = String(step?.content?.text || '').trim().split('\n')[0];
          if (text) return text.length > 120 ? text.slice(0, 119) + '\u2026' : text;
          return (step?.content?.tools || []).map(tool => this.toolTitle(tool)).join(' \u00b7 ');
        },
        assistantPerformanceLabel(item) {
          const values = this.assistantPerformanceValues(item);
          if (!values) return '';
          const parts = [];
          const ttfr = this.formatPerformanceDuration(values.ttfr);
          if (ttfr) parts.push('TTFR ' + ttfr);
          if (values.cachePercent !== null) parts.push('cache ' + this.formatCachePercent(values.cachePercent) + '%');
          const promptRate = this.formatPerformanceRate(values.promptRate);
          if (promptRate) parts.push(promptRate + ' pp/s');
          const generationRate = this.formatPerformanceRate(values.generationRate);
          if (generationRate) parts.push(generationRate + ' tg/s');
          return parts.join(' · ');
        },
        assistantPerformanceTooltip(item) {
          const values = this.assistantPerformanceValues(item);
          if (!values) return '';
          const lines = [];
          const ttfr = this.formatPerformanceDuration(values.ttfr);
          if (ttfr) lines.push('Time to first response: ' + ttfr);
          if (values.cachePercent !== null) lines.push('Prompt cache: ' + this.formatCachePercent(values.cachePercent) + '% (' + values.cached + ' cached, ' + values.processed + ' processed)');
          const promptRate = this.formatPerformanceRate(values.promptRate);
          if (promptRate) lines.push('Prompt processing: ' + promptRate + ' tokens/s');
          const generationRate = this.formatPerformanceRate(values.generationRate);
          if (generationRate) lines.push('Token generation: ' + generationRate + ' tokens/s' + (values.generated > 0 ? ' (' + values.generated + ' tokens)' : ''));
          return lines.join('\n');
        },
        itemMarkdownOptions(item) {
          const streaming = !String(item?.sealed_at || item?.SealedAt || '').trim();
          return {deferDiagrams: streaming, incremental: streaming};
        },
        thinkingLabel(reasoning) {
          const explicit = Number(reasoning?.tokens || reasoning?.Tokens || reasoning?.token_count || reasoning?.TokenCount || 0);
          const tokens = explicit > 0 ? explicit : this.estimateTextTokens(reasoning?.text || reasoning?.Text || '');
          const suffix = this.cavemanThinkingSuffix(reasoning);
          return 'thinking (' + tokens + ' tokens)' + suffix;
        },
        // thinkingStreaming is true while a step is still thinking: it is
        // open and has neither answered nor called a tool yet.
        thinkingStreaming(item) {
          if (String(item?.sealed_at || item?.SealedAt || '').trim()) return false;
          return !String(item?.content?.text || '').trim() && !(item?.content?.tools || []).length;
        },
        thinkingLineLabel(item) {
          const reasoning = item?.content?.reasoning || {};
          const explicit = Number(reasoning.tokens || reasoning.Tokens || 0);
          // While it streams the count follows the text; after, the model's own count wins.
          const estimate = this.estimateTextTokens(reasoning.text || reasoning.Text || '');
          const tokens = this.thinkingStreaming(item) ? Math.max(explicit, estimate) : (explicit > 0 ? explicit : estimate);
          return (this.thinkingStreaming(item) ? 'Thinking · ' : 'Thought · ') + tokens.toLocaleString() + ' tokens' + this.cavemanThinkingSuffix(reasoning);
        },
        thinkingOpen(item) { return !!this.thinkingOpenItems[this.timelineItemID(item)]; },
        setThinkingOpen(item, open) {
          const key = this.timelineItemID(item);
          if (!key || !!this.thinkingOpenItems[key] === !!open) return;
          const next = {...this.thinkingOpenItems};
          if (open) next[key] = true; else delete next[key];
          this.thinkingOpenItems = next;
        },
        // thinkingFollow keeps open, streaming thinking scrolled to its newest line.
        thinkingFollow(el, item) {
          this.reasoningDisplayText(item);
          if (!this.thinkingStreaming(item) || !this.thinkingOpen(item)) return;
          requestAnimationFrame(() => { el.scrollTop = el.scrollHeight; });
        },
        // modelWaitVisible shows the wait for the model's first output, with
        // its prompt preprocessing progress when the provider reports it.
        modelWaitVisible() {
          const snapshot = this.activeSnapshot();
          if (!(snapshot.Active || snapshot.active) || this.activeRetry()) return false;
          return String(snapshot.Status || snapshot.status || '') === 'waiting_llm';
        },
        // The line keeps its last label while it folds away, rather than
        // showing whatever the chat moved on to, such as a running tool.
        modelWaitLabel() {
          if (!this.modelWaitVisible()) return modelWaitLastLabel;
          const text = String(this.activeSnapshot().StatusText || this.activeSnapshot().status_text || '').trim();
          modelWaitLastLabel = text && text !== 'waiting_llm' ? text : 'Waiting for the model';
          return modelWaitLastLabel;
        },
        modelWaitPercent() {
          const match = /(\d{1,3})%/.exec(this.modelWaitLabel());
          return match ? Math.min(100, Number(match[1])) : null;
        },
        hasCavemanReasoning(reasoning) {
          return String(reasoning?.caveman || reasoning?.Caveman || '').trim().length > 0;
        },
        cavemanThinkingSuffix(reasoning) {
          if (!this.hasCavemanReasoning(reasoning)) return '';
          const explicit = Number(reasoning?.caveman_tokens || reasoning?.CavemanTokens || reasoning?.caveman_token_count || reasoning?.CavemanTokenCount || 0);
          const tokens = explicit > 0 ? explicit : this.estimateTextTokens(reasoning?.caveman || reasoning?.Caveman || '');
          return ' · caveman available (' + tokens + ' tokens)';
        },
        reasoningViewKey(item) {
          return this.timelineItemID(item) || String(item?.id || item?.ID || '');
        },
        reasoningView(item) {
          const key = this.reasoningViewKey(item);
          const view = key ? this.reasoningViews[key] : '';
          return view === 'caveman' ? 'caveman' : 'original';
        },
        setReasoningView(item, view) {
          const key = this.reasoningViewKey(item);
          if (!key) return;
          this.reasoningViews[key] = view === 'caveman' ? 'caveman' : 'original';
        },
        reasoningDisplayText(item) {
          const reasoning = item?.content?.reasoning || item?.Content?.Reasoning || {};
          if (this.reasoningView(item) === 'caveman') {
            return reasoning.caveman || reasoning.Caveman || '';
          }
          return reasoning.text || reasoning.Text || '';
        },
        estimateTextTokens(text) {
          const source = String(text || '').trim();
          if (!source) return 0;
          return Math.max(1, Math.ceil(source.length / 4));
        },
        markdownHTML(text, options = {}) { return renderMarkdown(text, options); },
        timelineMarkdownHTML(item, text, options = {}) { return renderTimelineMarkdown(item, text, options); },
        renderTimelineMarkdownElement(el, item, text, options = {}) { renderTimelineMarkdownIntoElement(el, item, text, options); },
        userMessageSourceQualifier(item) { return userMessageSourceQualifierText(item); },
        userMessageIcon(item) { return userMessageIconClass(item); },
        userMessageIsNotification(item) { return userMessageIsNotificationSource(item); },
        execNotice(item) { return execNotice(item); },
        // openNoticeInspector shows an exec notification in full.
        openNoticeInspector(item) {
          const notice = execNotice(item);
          if (!notice) return;
          const time = this.formatItemTime(item);
          this.toolInspector = {
            open: true, icon: userMessageIconClass(item), title: notice.title, subtitle: notice.detail,
            badge: notice.badge, badgeClass: notice.badgeClass,
            meta: [...(time ? [{label: 'time', value: time}] : []), ...notice.fields],
            command: '', output: notice.output, resultHTML: '',
          };
        },
        // activeRetry is the wait before the active chat retries a failed model
        // request, while there is one.
        activeRetry() {
          const snapshot = this.activeSnapshot();
          return snapshot.Active && snapshot.Retry ? snapshot.Retry : null;
        },
        retryHeadline() {
          const retry = this.activeRetry();
          if (!retry) return '';
          const left = Math.max(0, Math.ceil((Date.parse(retry.at) - this.activityNow) / 1000));
          const attempt = retry.max ? 'attempt ' + retry.attempt + ' of ' + retry.max : 'attempt ' + retry.attempt;
          return (retry.reason || 'Request failed') + ' · ' + (left > 0 ? 'retrying in ' + activityDuration(left * 1000) : 'retrying') + ' (' + attempt + ')';
        },
        // turnFailure is the error that ended the chat's last turn, while the
        // chat waits for the person to say what next.
        turnFailure() {
          const snapshot = this.activeSnapshot();
          const status = String(snapshot.Status || snapshot.status || '').toLowerCase();
          if (snapshot.Active || status !== 'error') return '';
          return String(snapshot.StatusText || snapshot.status_text || 'The request failed');
        },
        // suggestedModels are the models the provider had loaded when the
        // chat's model request failed, offered as a way forward unless the
        // chat already uses one of them.
        suggestedModels() {
          if (!this.activeRetry() && !this.turnFailure()) return [];
          const suggestion = this.activeSnapshot().ModelSuggestion;
          const models = Array.isArray(suggestion?.models) ? suggestion.models : [];
          if (!models.length || models.includes(this.activeModel())) return [];
          return models.slice(0, 3).map(id => ({provider_id: suggestion.provider_id, model_id: id, label: id.split('/').pop()}));
        },
        suggestedModelsNote() {
          const models = this.suggestedModels();
          if (!models.length) return '';
          const provider = models[0].provider_id || 'The provider';
          return provider + ' has ' + models.map(model => model.label).join(' and ') + ' loaded.';
        },
        async useSuggestedModel(model) {
          try {
            const retrying = !!this.activeRetry();
            const result = await this.rpc('set_model', {provider_id: model.provider_id, model_id: model.model_id});
            this.noteChatModelSet(result, model);
            // The waiting request asks for the old model: end it, then go on
            // with the new one.
            if (retrying) await this.rpc('give_up_retry', {});
            await this.rpc('continue', {});
          } catch (err) {
            this.showToast?.(String(err?.message || err));
          }
        },
        // noteChatModelSet applies what set_model answered for the chat.
        noteChatModelSet(result, model) {
          const contextWindow = Number(result?.context_window || 0);
          if (contextWindow > 0) {
            this.state.context_window = contextWindow;
            this.state.ContextWindow = contextWindow;
          }
          if (result?.model_info) {
            this.state.model_info = result.model_info;
            this.state.ModelInfo = result.model_info;
          }
          this.modelOptions = (this.modelOptions || []).map(item => Object.assign({}, item, {current: item.provider_id === model.provider_id && item.model_id === model.model_id}));
        },
        continueAfterFailure() { this.rpc('continue', {}).catch(err => this.showToast?.(String(err?.message || err))); },
        retryNow() { this.rpc('retry_now', {}).catch(err => this.showToast?.(String(err?.message || err))); },
        giveUpRetry() { this.rpc('give_up_retry', {}).catch(err => this.showToast?.(String(err?.message || err))); },
        statusText() { const snapshot = this.activeSnapshot(); return snapshot.StatusText || snapshot.status_text || snapshot.Status || 'idle'; },
        chatInterruptible() {
          const snapshot = this.activeSnapshot();
          return !!(snapshot.Active || snapshot.active);
        },
        chatContinuable() {
          const snapshot = this.activeSnapshot();
          return !!this.activeChatID() && String(snapshot.Status || snapshot.status || '').toLowerCase() === 'idle';
        },
        interruptArmed() {
          return this.interruptArmedChatID && this.interruptArmedChatID === String(this.activeChatID() || '');
        },
        interruptButtonTitle() {
          if (!this.chatInterruptible()) return this.chatContinuable() ? 'Continue conversation' : 'Koder is waiting';
          return this.interruptArmed() ? 'Interrupt immediately' : 'Stop after current turn';
        },
        syncInterruptArmed() {
          if (!this.interruptArmedChatID) return;
          if (!this.chatInterruptible() || this.interruptArmedChatID !== String(this.activeChatID() || '')) {
            this.interruptArmedChatID = '';
          }
        },
        clientDebugState() {
          const transcript = this.transcriptElement();
          const timeline = this.timeline();
          const renderWindow = this.timelineRenderWindowBounds(timeline);
          const renderedTurns = transcript ? transcript.querySelectorAll('.transcript-turn').length : 0;
          const domNodes = transcript ? transcript.querySelectorAll('*').length : 0;
          return {
            selected_session: this.state.session?.id || this.state.session?.ID || this.hydratingSession.id || '',
            selected_chat: String(this.activeChatID() || ''),
            document_visible: !document.hidden,
            window_focused: document.hasFocus(),
            composer_focused: this.$refs.composerInput === document.activeElement,
            viewport_width: window.innerWidth || 0,
            viewport_height: window.innerHeight || 0,
            transcript_scroll_top: transcript ? Math.round(transcript.scrollTop) : 0,
            transcript_scroll_height: transcript ? Math.round(transcript.scrollHeight) : 0,
            transcript_client_height: transcript ? Math.round(transcript.clientHeight) : 0,
            stick_to_bottom: !!this.transcriptStickToBottom,
            timeline_items_loaded: timeline.length,
            timeline_items_rendered: renderedTurns,
            transcript_dom_nodes: domNodes,
            markdown_cache_entries: markdownCacheSize(),
            last_ws_message_bytes: this.lastWSMessageBytes || 0,
            render_window_start: renderWindow.start,
            render_window_end: renderWindow.end,
            render_window_overscan: renderWindow.overscan,
            open_dialog: this.openDialogName(),
            interrupt_visible: this.chatInterruptible(),
            interrupt_armed: !!this.interruptArmed(),
          };
        },
        openDialogName() {
          const modal = this.modalOpenName();
          if (modal) return modal;
          if (this.showAccess) return 'access';
          return '';
        },
        modalOpenName() {
          if (this.confirmationDialog.open) return 'confirmation';
          if (this.userInputQuestions().length > 0) return 'user_input';
		  if (this.browserVoice?.open) return 'browser_voice';
          if (this.imageLightbox?.open) return 'image';
		  if (this.browserPreview?.open) return 'browser_preview';
          if (this.showBrowserEditor) return 'browser_settings';
          if (this.showCodexEditor) return 'codex_settings';
          if (this.showClaudeEditor) return 'claude_settings';
          if (this.showProviderEditor) return 'provider';
          if (this.showModelConfigEditor) return 'model_config';
          if (this.showMCPEditor) return 'mcp';
          if (this.showSessionEditor) return 'session_editor';
          if (this.showModels) return 'models';
          if (this.showSessions) return 'sessions';
          if (this.showSettings) return 'settings';
          return '';
        },
        reportClientStateSoon() {
          if (!this.connected || !this.clientID) return;
          if (this.clientStateTimer) clearTimeout(this.clientStateTimer);
          this.clientStateTimer = setTimeout(() => {
            this.clientStateTimer = null;
            if (!this.connected || !this.clientID) return;
            this.rpcOn(this.ws, 'client_state', this.clientDebugState()).catch(() => {});
          }, 180);
        },
        interruptChat() {
          const id = String(this.activeChatID() || '');
          if (!id) return;
          if (this.chatContinuable()) {
            this.rpc('continue', {}).catch(() => {});
            return;
          }
          if (!this.chatInterruptible()) return;
          if (this.interruptArmed()) {
            this.interruptArmedChatID = '';
            this.rpc('stop', {}).catch(() => {});
            return;
          }
          this.interruptArmedChatID = id;
          this.rpc('stop_after_turn', {}).catch(() => {
            if (this.interruptArmedChatID === id) this.interruptArmedChatID = '';
          });
        },
        activeChat() {
          const snapshot = this.activeSnapshot();
          return snapshot.chat || snapshot.Chat || {};
        },
        activeChatRole() {
          const chat = this.activeChat();
          return String(chat.workflow_role || chat.WorkflowRole || chat.role || chat.Role || 'general').trim() || 'general';
        },
        activeChatRoleLabel() {
          return this.activeChatRole().replace(/_/g, ' ');
        },
        activeChatRoleTooltip() {
          const chat = this.activeChat();
          const title = chat.title || chat.Title || '';
          const id = chat.id || chat.ID || this.activeChatID() || '';
          const lines = ['Kind: ' + this.activeChatRoleLabel()];
          if (title) lines.push('Title: ' + title);
          if (id) lines.push('Chat: ' + id);
          return lines.join('\n');
        },
        activeProvider() { const info = this.activeModelInfo(); return info.provider_id || info.ProviderID || this.activeSnapshot()?.chat?.provider_id || this.activeSnapshot()?.Chat?.ProviderID || this.activeSnapshot()?.chat?.ProviderID || this.state.snapshot?.Chat?.ProviderID || ''; },
        activeModel() { const info = this.activeModelInfo(); return info.model_id || info.ModelID || this.activeSnapshot()?.chat?.model_id || this.activeSnapshot()?.Chat?.ModelID || this.activeSnapshot()?.chat?.ModelID || this.state.snapshot?.Chat?.ModelID || ''; },
        activeModelInfo() { return this.state.model_info || this.state.ModelInfo || {}; },
        activeProviderLabel() { return this.activeModelInfo().provider_label || this.activeProvider(); },
        // The model by name, with its provider only when several are enabled.
        activeModelLabel() {
          const model = this.activeModel();
          return this.activeModelInfo().show_provider && model ? model + ' · ' + this.activeProviderLabel() : model;
        },
        formatTokens(value) {
          const n = Number(value || 0);
          if (!Number.isFinite(n) || n <= 0) return 'unknown';
          if (n >= 1000) return (n / 1000).toFixed(n >= 100000 ? 0 : 1).replace(/\.0$/, '') + 'K';
          return String(Math.round(n));
        },
        formatContextTokens(value) {
          const n = Number(value || 0);
          if (!Number.isFinite(n) || n < 0) return 'unknown';
          if (n === 0) return '0';
          return this.formatTokens(n);
        },
        compactionContextLabel(item) {
          const content = compactionContent(item);
          const before = Number(firstValue(content, ['before_context_tokens', 'BeforeContextTokens']) || 0);
          const after = Number(firstValue(content, ['after_context_tokens', 'AfterContextTokens']) || 0);
          if (before > 0 && after > 0) return this.formatContextTokens(before) + ' → ' + this.formatContextTokens(after) + ' context tokens';
          if (before > 0) return this.formatContextTokens(before) + ' context tokens before';
          if (after > 0) return this.formatContextTokens(after) + ' context tokens after';
          return '';
        },
        capabilityLabel(value, known) {
          if (value) return 'yes';
          return known ? 'no' : 'unknown';
        },
        activeModelTooltip() {
          const info = this.activeModelInfo();
          const contextWindow = info.context_window || info.ContextWindow || this.state.context_window || this.state.ContextWindow || 0;
          const known = !!(info.capabilities_known || info.CapabilitiesKnown);
          const source = info.capability_source || info.CapabilitySource || '';
          const lines = [
            this.activeModel() + ' · ' + this.activeProviderLabel(),
            'Context: ' + this.formatTokens(contextWindow) + ' tokens',
            'Chat: ' + (info.supports_chat === false || info.SupportsChat === false ? 'no' : 'yes'),
            'STT: ' + this.capabilityLabel(info.supports_stt || info.SupportsSTT, known),
            'TTS: ' + this.capabilityLabel(info.supports_tts || info.SupportsTTS, known),
            'Tools: ' + (info.supports_tools === false || info.SupportsTools === false ? 'no' : 'yes'),
            'Images: ' + this.capabilityLabel(info.supports_images || info.SupportsImages, known),
            'PDFs: ' + this.capabilityLabel(info.supports_pdfs || info.SupportsPDFs, known),
          ];
		  if (info.follows_default || info.FollowsDefault) lines.unshift('Assignment: follows system default');
          if (source) lines.push('Source: ' + source);
          return lines.join('\n');
        },
        activeContextTokens() {
          const snapshot = this.activeSnapshot();
          const context = snapshot.Context || snapshot.context || {};
          const total = context.TotalTokens || context.total_tokens || 0;
          if (total > 0) return total;
          const chat = this.activeChat();
          if (chat.ContextTokensKnown || chat.context_tokens_known) {
            return chat.LastKnownContextTokens || chat.last_known_context_tokens || 0;
          }
          return 0;
        },
        usageField(usage, pascal, snake) {
          return Number((usage && (usage[pascal] ?? usage[snake])) || 0);
        },
        activeTokenUsage() {
          const snapshot = this.activeSnapshot();
          const chat = this.activeChat();
          return snapshot.TokenUsage || snapshot.token_usage || chat.TokenUsage || chat.token_usage || {};
        },
        activeTokenUsageLabel() {
          const usage = this.activeTokenUsage();
          const total = this.usageField(usage, 'TotalTokens', 'total_tokens');
          const prompt = this.usageField(usage, 'PromptTokens', 'prompt_tokens');
          const completion = this.usageField(usage, 'CompletionTokens', 'completion_tokens');
          if (!total && !prompt && !completion) return '0 used since compact';
          const parts = [];
          if (total) parts.push(this.formatContextTokens(total) + ' total');
          if (prompt) parts.push(this.formatContextTokens(prompt) + ' in');
          if (completion) parts.push(this.formatContextTokens(completion) + ' out');
          return parts.join(' · ');
        },
        activeCachedTokenLabel() {
          const cached = this.usageField(this.activeTokenUsage(), 'CachedTokens', 'cached_tokens');
          return cached ? this.formatContextTokens(cached) + ' cached' : '0 cached';
        },
        activeContextWindow() {
          const info = this.activeModelInfo();
          return info.context_window || info.ContextWindow || this.state.context_window || this.state.ContextWindow || 0;
        },
        activeContextPercent() {
          const windowSize = this.activeContextWindow();
          const tokens = this.activeContextTokens();
          if (!windowSize || !tokens) return 0;
          return Math.max(0, Math.min(999, Math.round((tokens / windowSize) * 100)));
        },
        activeContextFillPercent() {
          return Math.max(0, Math.min(100, this.activeContextPercent()));
        },
        activeContextLabel() {
          if (!this.activeContextTokens()) return 'Context unknown';
          return 'Context ' + this.activeContextPercent() + '%';
        },
        activeContextTokenLabel() {
          if (!this.activeContextTokens()) return 'unknown / ' + this.formatTokens(this.activeContextWindow());
          return this.formatContextTokens(this.activeContextTokens()) + ' / ' + this.formatTokens(this.activeContextWindow());
        },
        activeContextTooltip() {
          const tokens = this.activeContextTokens();
          const windowSize = this.activeContextWindow();
          if (!tokens) return 'Context: unknown\nKoder only shows provider-reported context usage from successful turns.';
          const pct = this.activeContextPercent();
          const lines = ['Context: ' + this.formatContextTokens(tokens) + ' / ' + this.formatTokens(windowSize) + ' tokens (' + pct + '%)'];
          if (windowSize > 0) lines.push('Remaining: ' + this.formatContextTokens(Math.max(0, windowSize - tokens)) + ' tokens');
          const usage = this.activeTokenUsage();
          const total = this.usageField(usage, 'TotalTokens', 'total_tokens');
          const prompt = this.usageField(usage, 'PromptTokens', 'prompt_tokens');
          const completion = this.usageField(usage, 'CompletionTokens', 'completion_tokens');
          const cached = this.usageField(usage, 'CachedTokens', 'cached_tokens');
          lines.push('Token burn since compact: ' + this.formatContextTokens(total) + ' total, ' + this.formatContextTokens(prompt) + ' input, ' + this.formatContextTokens(completion) + ' output, ' + this.formatContextTokens(cached) + ' cached');
          return lines.join('\n');
        },
        activeContextStyle() {
          return 'width: ' + this.activeContextFillPercent() + '%;';
        },
        activeContextClass() {
          const pct = this.activeContextPercent();
          if (pct >= 90) return 'context-danger';
          if (pct >= 75) return 'context-warn';
          return '';
        },
        milestones() { return this.state.milestones || this.state.Milestones || {}; },
		allMilestoneItems() { return this.milestones().milestones || this.milestones().Milestones || []; },
		milestoneArchived(milestone) { return !!(milestone && (milestone.archived || milestone.Archived)); },
		taskArchived(task) { return !!(task && (task.archived || task.Archived)); },
		milestoneItems() {
		  const items = this.allMilestoneItems();
		  return this.showArchivedPlanning ? items : items.filter(item => !this.milestoneArchived(item));
		},
		archivedPlanningCount() {
		  const milestones = this.allMilestoneItems().filter(item => this.milestoneArchived(item)).length;
		  const tasks = this.taskItems().filter(item => this.taskArchived(item)).length;
		  return milestones + tasks;
		},
		toggleArchivedPlanning() {
		  this.showArchivedPlanning = !this.showArchivedPlanning;
		  writePreference('showArchivedPlanning', this.showArchivedPlanning ? 'true' : 'false');
		},
        visibleMilestones() {
          const items = this.milestoneItems();
		  return items.filter(milestone => this.milestoneArchived(milestone) || this.milestoneStatusFilterEnabled(this.milestoneStatus(milestone)));
        },
        visibleMilestoneTree() {
          const items = this.visibleMilestones();
          const byKey = new Map();
          const nodes = items.map(milestone => ({milestone, children: [], depth: 0, orphan: false}));
          for (const node of nodes) {
            const milestoneKey = this.milestoneKey(node.milestone);
            if (milestoneKey) byKey.set(milestoneKey, node);
          }
          const roots = [];
          for (const node of nodes) {
            const parentKey = this.milestoneDependsOnKey(node.milestone);
            const parent = parentKey ? byKey.get(parentKey) : null;
            if (parent && parent !== node) {
              parent.children.push(node);
              continue;
            }
            node.orphan = !!parentKey && !parent;
            roots.push(node);
          }
          return roots;
        },
        flattenedMilestones() {
          const out = [];
          const visit = (node, depth, seen) => {
            const milestoneKey = this.milestoneKey(node.milestone);
            if (milestoneKey && seen.has(milestoneKey)) return;
            const nextSeen = new Set(seen);
            if (milestoneKey) nextSeen.add(milestoneKey);
            out.push({...node, depth});
            for (const child of node.children) visit(child, depth + 1, nextSeen);
          };
          for (const node of this.visibleMilestoneTree()) visit(node, 0, new Set());
          return out;
        },
        closedMilestoneCount() {
          return this.milestoneItems().filter(milestone => {
            const status = this.milestoneStatus(milestone);
            return status === 'completed' || status === 'cancelled';
          }).length;
        },
        milestoneStatusFilterOptions() {
          return this.statusFilterOptions(this.milestoneItems().map(milestone => this.milestoneStatus(milestone)), this.milestoneFilterStatuses(), status => ({
            status,
            label: this.milestoneStatusLabel(status),
            icon: this.milestoneIcon(status),
            count: 0,
          }));
        },
        milestoneStatusLabel(status) {
          const value = String(status || '').trim();
          if (value === 'completed') return 'Completed';
          return this.statusLabel(value);
        },
        milestoneFilterStatuses() {
          return ['executing', 'decomposing', 'ready', 'pending', 'completed', 'blocked', 'cancelled'];
        },
        milestoneStatusFilterEnabled(status) {
          return !this.hiddenMilestoneStatuses[String(status || 'pending')];
        },
        toggleMilestoneStatusFilter(status) {
          const key = String(status || 'pending');
          this.hiddenMilestoneStatuses = {...this.hiddenMilestoneStatuses, [key]: !this.hiddenMilestoneStatuses[key]};
          writeJSONPreference('hiddenMilestoneStatuses', this.hiddenMilestoneStatuses);
        },
        milestoneStatusFilterTitle(filter) {
          return (this.milestoneStatusFilterEnabled(filter.status) ? 'Hide ' : 'Show ') + filter.label + ' milestones';
        },
        milestoneSummary() { return this.milestones().summary || this.milestones().Summary || ''; },
        milestoneKey(m) { return m.Key || m.key || ''; },
        milestoneTitle(m) { return m.Title || m.title || this.milestoneKey(m); },
        milestoneStatus(m) { return m.Status || m.status || 'pending'; },
        milestoneNotes(m) { return m.Notes || m.notes || ''; },
        milestoneDependsOnKey(m) { return m.DependsOnKey || m.depends_on_key || ''; },
        milestoneTreeTitle(node) {
          const notes = this.milestoneNotes(node.milestone);
          if (!node.orphan) return notes;
          const parentKey = this.milestoneDependsOnKey(node.milestone);
          return (notes ? notes + '\n' : '') + 'Depends on hidden or missing milestone ' + parentKey;
        },
        milestoneExpanded(milestoneKey) { return !!this.expandedMilestones[milestoneKey]; },
        toggleMilestone(milestoneKey) {
          if (!milestoneKey) return;
          this.expandedMilestones = {...this.expandedMilestones, [milestoneKey]: !this.expandedMilestones[milestoneKey]};
          this.writeMilestoneExpansion();
        },
        milestoneIcon(status) {
          if (status === 'completed') return 'bi-check-circle-fill text-success';
          if (status === 'cancelled') return 'bi-x-circle-fill text-secondary';
          if (status === 'blocked') return 'bi-exclamation-octagon-fill text-danger';
          if (status === 'decomposing' || status === 'executing') return 'bi-arrow-repeat text-primary';
          if (status === 'ready') return 'bi-play-circle text-info';
          return 'bi-circle text-secondary';
        },
        milestoneBadge(status) {
          if (status === 'completed') return 'planning-badge-completed';
          if (status === 'cancelled') return 'planning-badge-cancelled';
          if (status === 'blocked') return 'planning-badge-blocked';
          if (status === 'decomposing') return 'planning-badge-decomposing';
          if (status === 'executing') return 'planning-badge-executing';
          if (status === 'ready') return 'planning-badge-ready';
          return 'planning-badge-pending';
        },
        taskItems() { return this.state.tasks || this.state.Tasks || []; },
        tasksByMilestone() { return this.state.tasks_by_milestone || this.state.TasksByKey || {}; },
        taskItemsForMilestone(milestone) {
          const milestoneKey = this.milestoneKey(milestone);
          const grouped = this.tasksByMilestone();
		  if (grouped && Object.prototype.hasOwnProperty.call(grouped, milestoneKey)) {
			const items = grouped[milestoneKey] || [];
			return this.showArchivedPlanning ? items : items.filter(item => !this.taskArchived(item));
		  }
          return [];
        },
        milestoneTaskCounts(milestone) {
          const counts = {total: 0, completed: 0, active: 0, failed: 0, cancelled: 0, pending: 0};
          for (const task of this.taskItemsForMilestone(milestone)) {
            counts.total++;
            const status = this.taskStatus(task);
            if (status === 'completed') counts.completed++;
            else if (status === 'in_progress') counts.active++;
            else if (status === 'failed' || status === 'blocked') counts.failed++;
            else if (status === 'cancelled') counts.cancelled++;
            else counts.pending++;
          }
          return counts;
        },
        milestoneTaskSummary(milestone) {
          const counts = this.milestoneTaskCounts(milestone);
          if (!counts.total) return '0 tasks';
          const details = [];
          if (counts.active) details.push(counts.active + ' active');
          if (counts.failed) details.push(counts.failed + ' failed');
          if (counts.cancelled) details.push(counts.cancelled + ' cancelled');
          if (counts.pending) details.push(counts.pending + ' pending');
          const suffix = details.length ? ' · ' + details.join(' · ') : '';
          return counts.completed + '/' + counts.total + ' done' + suffix;
        },
        milestoneProgressPercent(milestone, key) {
          const counts = this.milestoneTaskCounts(milestone);
          if (!counts.total) return key === 'pending' ? 100 : 0;
          return Math.max(0, Math.min(100, ((counts[key] || 0) / counts.total) * 100));
        },
        milestoneProgressStyle(milestone, key) {
          return 'flex-basis: ' + this.milestoneProgressPercent(milestone, key).toFixed(2) + '%;';
        },
        milestoneProgressTitle(milestone) {
          const counts = this.milestoneTaskCounts(milestone);
          if (!counts.total) return '0 tasks';
          const parts = [
            counts.completed + ' done',
            counts.active + ' active',
            counts.failed + ' failed',
            counts.cancelled + ' cancelled',
            counts.pending + ' pending',
          ];
          return parts.join(' · ');
        },
        taskStatus(task) { return task.Status || task.status || 'pending'; },
        taskNote(task) { return String(task?.Note || task?.note || '').trim(); },
        taskTitle(task) {
          const content = String(task?.Content || task?.content || '').trim();
          const note = this.taskNote(task);
          return note ? content + '\n' + note : content;
        },
        taskIcon(status) {
          if (status === 'completed') return 'bi-check-circle-fill text-success';
          if (status === 'in_progress') return 'bi-arrow-repeat text-primary';
          if (status === 'failed' || status === 'blocked') return 'bi-exclamation-octagon-fill text-danger';
          if (status === 'cancelled') return 'bi-x-circle-fill text-secondary';
          return 'bi-circle text-secondary';
        },
        taskBadge(status) {
          if (status === 'completed') return 'planning-badge-completed';
          if (status === 'in_progress') return 'planning-badge-executing';
          if (status === 'failed' || status === 'blocked') return 'planning-badge-blocked';
          if (status === 'cancelled') return 'planning-badge-cancelled';
          return 'planning-badge-pending';
        },
        chatID(chat) { return String(chat?.ID || chat?.id || '').trim(); },
        chatTitle(chat) {
          const title = String(chat?.Title || chat?.title || '').trim();
          return title || 'Chat';
        },
        chatByID(id) {
          const target = String(id || '').trim();
          return (this.state.chats || this.state.Chats || []).find(chat => this.chatID(chat) === target) || null;
        },
        chatArchived(chat) { return !!(chat?.Archived || chat?.archived); },
        visibleChats() {
          const chats = this.state.chats || this.state.Chats || [];
          return chats.filter(chat => this.chatStatusFilterEnabled(this.chatFilterStatus(chat)));
        },
        archivedChatCount() {
          return (this.state.chats || this.state.Chats || []).filter(chat => this.chatArchived(chat)).length;
        },
        chatStatusFilterOptions() {
          return this.statusFilterOptions((this.state.chats || this.state.Chats || []).map(chat => this.chatFilterStatus(chat)), this.chatFilterStatuses(), status => ({
            status,
            label: status === 'archived' ? 'Archived' : this.statusLabel(status),
            icon: status === 'archived' ? 'bi-archive' : this.chatStatusIconForValue(status),
            count: 0,
          }));
        },
        chatFilterStatuses() {
          return ['running_tools', 'streaming_response', 'streaming_thoughts', 'waiting_llm', 'waiting_approval', 'idle', 'error', 'archived'];
        },
        chatFilterStatus(chat) {
          if (this.chatArchived(chat)) return 'archived';
          return this.chatStatusValue(chat);
        },
        chatStatusFilterEnabled(status) {
          return !this.hiddenChatStatuses[String(status || 'idle')];
        },
        toggleChatStatusFilter(status) {
          const key = String(status || 'idle');
          this.hiddenChatStatuses = {...this.hiddenChatStatuses, [key]: !this.hiddenChatStatuses[key]};
          writeJSONPreference('hiddenChatStatuses', this.hiddenChatStatuses);
        },
        // Status filters for the sidebar's lists (chats, milestones) share one
        // dropdown of checkboxes, so each list header stays on one line.
        filterOptions(kind) { return kind === 'milestones' ? this.milestoneStatusFilterOptions() : this.chatStatusFilterOptions(); },
        filterEnabled(kind, status) { return kind === 'milestones' ? this.milestoneStatusFilterEnabled(status) : this.chatStatusFilterEnabled(status); },
        toggleFilter(kind, status) { if (kind === 'milestones') this.toggleMilestoneStatusFilter(status); else this.toggleChatStatusFilter(status); },
        // filterHiding reports whether the filter hides anything in the list now;
        // filterUnticked whether any status is unticked, even one with no items.
        filterHiding(kind) { return this.filterOptions(kind).some(option => option.count > 0 && !this.filterEnabled(kind, option.status)); },
        filterUnticked(kind) { return this.filterOptions(kind).some(option => !this.filterEnabled(kind, option.status)); },
        showAllFilter(kind) {
          if (kind === 'milestones') { this.hiddenMilestoneStatuses = {}; writeJSONPreference('hiddenMilestoneStatuses', {}); }
          else { this.hiddenChatStatuses = {}; writeJSONPreference('hiddenChatStatuses', {}); }
        },
        // filterSummary names what the filter lets through: All, the one or two
        // statuses it hides or shows, or how many statuses it shows.
        filterSummary(kind) {
          const options = this.filterOptions(kind);
          const shown = options.filter(option => this.filterEnabled(kind, option.status));
          const hidden = options.filter(option => !this.filterEnabled(kind, option.status));
          const names = list => list.map(option => option.label.toLowerCase()).join(', ');
          if (hidden.length === 0) return 'All';
          if (shown.length === 0) return 'None';
          if (hidden.length <= 2) return 'No ' + names(hidden);
          if (shown.length <= 2) return names(shown).replace(/^./, c => c.toUpperCase());
          return shown.length + ' of ' + options.length;
        },
        filterTitle(kind, what) {
          const hidden = this.filterOptions(kind).filter(option => !this.filterEnabled(kind, option.status)).reduce((sum, option) => sum + option.count, 0);
          return 'Choose which ' + what + ' to show' + (hidden ? ' (' + hidden + ' hidden now)' : '');
        },
        toggleFilterMenu(kind) { this.filterMenuOpen = this.filterMenuOpen === kind ? '' : kind; },
        chatSnapshot(chat) {
          const id = this.chatID(chat);
          const snapshots = this.state.snapshots || this.state.Snapshots || {};
          return snapshots[id] || snapshots[String(id)] || {};
        },
        chatContextTokens(chat) {
          const snapshot = this.chatSnapshot(chat);
          const context = snapshot.Context || snapshot.context || {};
          const liveTotal = context.TotalTokens || context.total_tokens || 0;
          if (liveTotal > 0) return liveTotal;
          if (chat.ContextTokensKnown || chat.context_tokens_known) {
            return chat.LastKnownContextTokens || chat.last_known_context_tokens || 0;
          }
          return 0;
        },
        chatContextWindow() {
          const info = this.activeModelInfo();
          return info.context_window || info.ContextWindow || this.state.context_window || this.state.ContextWindow || 0;
        },
        chatContextPercent(chat) {
          const windowSize = this.chatContextWindow();
          const tokens = this.chatContextTokens(chat);
          if (!windowSize || !tokens) return 0;
          return Math.max(0, Math.min(999, Math.round((tokens / windowSize) * 100)));
        },
        chatContextLabel(chat) {
          if (!this.chatContextTokens(chat)) return '(ctx unknown)';
          const pct = this.chatContextPercent(chat);
          return '(' + pct + '% ctx)';
        },
        chatContextTooltip(chat) {
          const tokens = this.chatContextTokens(chat);
          const windowSize = this.chatContextWindow();
          if (!tokens) return 'Context: unknown\nKoder only shows provider-reported context usage from successful turns.';
          const pct = this.chatContextPercent(chat);
          const lines = ['Context: ' + this.formatContextTokens(tokens) + ' / ' + this.formatTokens(windowSize) + ' tokens (' + pct + '%)'];
          if (windowSize > 0) {
            lines.push('Remaining: ' + this.formatContextTokens(Math.max(0, windowSize - tokens)) + ' tokens');
          }
          const provider = this.activeProvider();
          const model = this.activeModel();
          if (provider || model) lines.push('Model: ' + [provider, model].filter(Boolean).join(' / '));
          return lines.join('\n');
        },
        chatStatus(chat) {
          const id = this.chatID(chat);
          const statuses = this.state.chat_statuses || this.state.ChatStatuses || [];
          return statuses.find(status => (status.chat_id || status.ChatID) === id) || {chat_id: id, status: 'idle', status_text: 'Idle'};
        },
        chatStatusBusy(status) {
          if (!status) return false;
          if (status.busy || status.Busy) return true;
          if (Number(status.pending_approvals ?? status.PendingApprovals ?? 0) > 0) return true;
          if (Number(status.pending_user_input ?? status.PendingUserInput ?? 0) > 0) return true;
          const value = String(status.status || status.Status || 'idle');
          return ['running', 'waiting_llm', 'streaming_thoughts', 'streaming_response', 'running_tools', 'waiting_approval', 'waiting_input'].includes(value);
        },
        sessionChatStatuses() {
          const chatIDs = new Set((this.state.chats || this.state.Chats || []).map(chat => this.chatID(chat)).filter(Boolean));
          const statuses = this.state.chat_statuses || this.state.ChatStatuses || [];
          return statuses.filter(status => chatIDs.has(String(status.chat_id || status.ChatID || '').trim()));
        },
        sessionBusyChatCount() {
          return this.sessionChatStatuses().filter(status => this.chatStatusBusy(status)).length;
        },
        chatStatusWaiting(status) {
          if (Number(status.pending_approvals ?? status.PendingApprovals ?? 0) > 0) return true;
          if (Number(status.pending_user_input ?? status.PendingUserInput ?? 0) > 0) return true;
          return ['waiting_approval', 'waiting_input'].includes(String(status.status || status.Status || ''));
        },
        // The tab is "away" when it is hidden behind another tab or its window
        // is not focused, so a finished turn or a question can flag the tab.
        tabAway() {
          return document.hidden || !document.hasFocus();
        },
        syncBrowserTabActivity() {
          const sessionID = this.currentSessionID();
          const busy = !!sessionID && this.sessionBusyChatCount() > 0;
          const waiting = !!sessionID && this.sessionChatStatuses().some(status => this.chatStatusWaiting(status));
          const working = busy && !waiting;
          if (working) this.tabAttention = '';
          else if (this.tabAway() && waiting) this.tabAttention = 'waiting';
          else if (this.tabAway() && this.tabWasWorking) this.tabAttention = 'done';
          this.tabWasWorking = working;
          if (this.tabAttention && !this.tabAttentionTimer) {
            this.tabAttentionTimer = setInterval(() => { this.tabAttentionBlink = !this.tabAttentionBlink; this.renderTabTitle(); }, 1200);
          } else if (!this.tabAttention && this.tabAttentionTimer) {
            clearInterval(this.tabAttentionTimer);
            this.tabAttentionTimer = null;
            this.tabAttentionBlink = false;
          }
          this.renderTabTitle(busy);
          this.renderTabActivityIcon(this.tabAttention || (busy ? 'busy' : ''));
        },
        clearTabAttention() {
          if (!this.tabAttention || this.tabAway()) return;
          this.tabAttention = '';
          this.syncBrowserTabActivity();
        },
        renderTabTitle(busy = this.currentSessionID() && this.sessionBusyChatCount() > 0) {
          const sessionTitle = this.currentSessionID() ? this.sessionTitle(this.currentSession()) : '';
          if (!sessionTitle) {
            document.title = 'koder';
            return;
          }
          let prefix = busy ? '● ' : '';
          if (this.tabAttention === 'waiting') prefix = this.tabAttentionBlink ? '✋ Needs you · ' : '✋ ';
          if (this.tabAttention === 'done') prefix = this.tabAttentionBlink ? '✓ Done · ' : '✓ ';
          document.title = prefix + sessionTitle + ' · koder';
        },
        renderTabActivityIcon(mode) {
          let icon = this.tabActivityIcon;
          if (!icon || !icon.isConnected) {
            icon = document.getElementById('koder-tab-activity-icon');
            if (!icon) {
              icon = document.createElement('link');
              icon.id = 'koder-tab-activity-icon';
              icon.rel = 'icon';
              document.head.appendChild(icon);
            }
            this.tabActivityIcon = icon;
            this.tabActivityIconMode = null;
          }
          if (mode === this.tabActivityIconMode) return;
          this.tabActivityIconMode = mode;
          if (!mode) {
            icon.type = 'image/svg+xml';
            icon.sizes = 'any';
            icon.href = '/assets/koder-logo.svg';
            return;
          }
          const canvas = document.createElement('canvas');
          canvas.width = 32;
          canvas.height = 32;
          const ctx = canvas.getContext('2d');
          if (!ctx) return;
          ctx.lineCap = 'round';
          if (mode === 'busy') {
            ctx.lineWidth = 4;
            ctx.strokeStyle = 'rgba(108, 117, 125, .45)';
            ctx.beginPath();
            ctx.arc(16, 16, 11, 0, Math.PI * 2);
            ctx.stroke();
            ctx.strokeStyle = '#0d6efd';
            ctx.beginPath();
            ctx.arc(16, 16, 11, 0, Math.PI * 1.25);
            ctx.stroke();
            ctx.fillStyle = '#6ea8fe';
            ctx.beginPath();
            ctx.arc(16, 16, 3, 0, Math.PI * 2);
            ctx.fill();
          } else {
            // The koder logo with a badge: green when a turn finished, orange
            // when a chat waits for an approval or an answer.
            ctx.scale(32 / 24, 32 / 24);
            ctx.fillStyle = '#0d6efd';
            ctx.beginPath();
            ctx.roundRect(0, 0, 24, 24, 4);
            ctx.fill();
            ctx.strokeStyle = '#fff';
            ctx.lineWidth = 2.4;
            ctx.lineJoin = 'round';
            ctx.stroke(new Path2D('M7 6v12M17 6l-6 6 6 6'));
            ctx.setTransform(1, 0, 0, 1, 0, 0);
            ctx.fillStyle = '#fff';
            ctx.beginPath();
            ctx.arc(24.5, 7.5, 7.5, 0, Math.PI * 2);
            ctx.fill();
            ctx.fillStyle = mode === 'waiting' ? '#fd7e14' : '#198754';
            ctx.beginPath();
            ctx.arc(24.5, 7.5, 6, 0, Math.PI * 2);
            ctx.fill();
          }
          icon.type = 'image/png';
          icon.sizes = '32x32';
          icon.href = canvas.toDataURL('image/png');
        },
        chatPendingApprovals(chat) {
          const status = this.chatStatus(chat);
          const value = status.pending_approvals ?? status.PendingApprovals ?? 0;
          return Number(value) || 0;
        },
        chatPendingUserInput(chat) {
          const status = this.chatStatus(chat);
          const value = status.pending_user_input ?? status.PendingUserInput ?? 0;
          return Number(value) || 0;
        },
        chatStatusValue(chat) {
          if (this.chatPendingUserInput(chat) > 0) return 'waiting_input';
          if (this.chatPendingApprovals(chat) > 0) return 'waiting_approval';
          const status = this.chatStatus(chat);
          return String(status.status || status.Status || 'idle');
        },
        chatStatusLabel(chat) {
          const pendingInput = this.chatPendingUserInput(chat);
          if (pendingInput > 0) return pendingInput === 1 ? 'Waiting for input' : 'Waiting for ' + pendingInput + ' answers';
          const pending = this.chatPendingApprovals(chat);
          if (pending > 0) return pending === 1 ? 'Waiting for approval' : 'Waiting for ' + pending + ' approvals';
          const status = this.chatStatus(chat);
          const text = status.status_text || status.StatusText || '';
          if (text) return text;
          const value = this.chatStatusValue(chat);
          const labels = {
            idle: 'Idle',
            waiting_llm: 'Waiting for LLM',
            streaming_thoughts: 'Streaming reasoning',
            streaming_response: 'Streaming response',
            running_tools: 'Running tools',
            waiting_approval: 'Waiting for approval',
            waiting_input: 'Waiting for input',
            running: 'Running',
            completed: 'Completed',
            failed: 'Failed',
            cancelled: 'Cancelled',
            error: 'Error',
          };
          return labels[value] || value.replaceAll('_', ' ');
        },
        chatActivity(chat) {
          return chat.activity || chat.Activity || {};
        },
        chatActivitySummary(chat) {
          const activity = this.chatActivity(chat);
          return String(activity.summary || activity.Summary || '').trim();
        },
        chatActivityLabel(chat) {
          const activity = this.chatActivity(chat);
          const summary = this.chatActivitySummary(chat);
          const phase = String(activity.phase || activity.Phase || '').trim();
          const rawProgress = activity.progress_percent ?? activity.ProgressPercent;
          const progress = rawProgress === null || rawProgress === undefined ? '' : ' · ' + rawProgress + '%';
          return (phase ? phase + ': ' : '') + summary + progress;
        },
        statusLabel(status) {
          const value = String(status || '').trim();
          const labels = {
            idle: 'Idle',
            waiting_llm: 'Waiting',
            streaming_thoughts: 'Reasoning',
            streaming_response: 'Streaming',
            running_tools: 'Tools',
            waiting_approval: 'Approval',
            waiting_input: 'Input',
            running: 'Running',
            pending: 'Pending',
            ready: 'Ready',
            decomposing: 'Decomposing',
            executing: 'Executing',
            completed: 'Done',
            failed: 'Failed',
            blocked: 'Blocked',
            cancelled: 'Cancelled',
            error: 'Error',
          };
          return labels[value] || value.replaceAll('_', ' ');
        },
        statusFilterOptions(statuses, baseline, build) {
          const counts = new Map();
          for (const raw of statuses) {
            const status = String(raw || '').trim();
            if (!status) continue;
            counts.set(status, (counts.get(status) || 0) + 1);
          }
          const keys = new Set(Array.isArray(baseline) ? baseline.map(status => String(status || '').trim()).filter(Boolean) : []);
          for (const status of counts.keys()) keys.add(status);
          return Array.from(keys).sort((a, b) => this.statusSortIndex(a) - this.statusSortIndex(b) || a.localeCompare(b)).map(status => {
            const option = build(status);
            option.count = counts.get(status) || 0;
            return option;
          });
        },
        statusSortIndex(status) {
          const order = ['running', 'waiting_llm', 'streaming_thoughts', 'streaming_response', 'running_tools', 'waiting_input', 'waiting_approval', 'executing', 'decomposing', 'ready', 'pending', 'idle', 'completed', 'failed', 'blocked', 'cancelled', 'error', 'archived'];
          const idx = order.indexOf(String(status || ''));
          return idx >= 0 ? idx : order.length;
        },
        chatStatusClass(chat) {
          const value = this.chatStatusValue(chat).replaceAll('_', '-');
          return 'status-' + value;
        },
        chatStatusIcon(chat) {
          return this.chatStatusIconForValue(this.chatStatusValue(chat));
        },
        chatStatusIconForValue(value) {
          if (value === 'waiting_input') return 'bi-question-circle-fill';
          if (value === 'waiting_approval') return 'bi-exclamation-triangle-fill';
          if (value === 'error' || value === 'failed') return 'bi-exclamation-triangle-fill';
          if (value === 'cancelled') return 'bi-x-circle-fill';
          if (value === 'completed') return 'bi-check-circle-fill';
          if (value === 'running_tools') return 'bi-tools';
          if (value === 'waiting_llm') return 'bi-hourglass-split';
          if (value === 'streaming_response' || value === 'streaming_thoughts' || value === 'running') return 'bi-arrow-repeat';
          return 'bi-circle';
        },
        activeWorktree() { const chat = this.activeChat(); return chat?.Worktree || chat?.worktree || null; },
        activeCheckoutRoot() { const wt = this.activeWorktree(); const session = this.state.session || this.state.Session || {}; return String(wt?.working_directory || wt?.WorkingDirectory || wt?.path || wt?.Path || session.ProjectRoot || session.project_root || this.state.project_root || ''); },
        gitStatus() { return this.state.workspace_status || this.state.Workspace || {}; },
        gitDiff() { return this.state.git_diff || this.state.GitDiff || {}; },
        gitFiles() { return this.gitDiff().files || this.gitDiff().Files || []; },
        gitTreeRows() {
          const root = {kind: 'dir', name: '', path: '', children: new Map(), file: {additions: 0, deletions: 0, files: 0}};
          for (const file of this.gitFiles()) {
            const path = String(file.path || file.Path || '').trim().replace(/^\/+/, '').replace(/\/+$/, '');
            if (!path) continue;
            const parts = path.split('/').filter(Boolean);
            let node = root;
            parts.forEach((part, idx) => {
              const isLeaf = idx === parts.length - 1;
              const childPath = parts.slice(0, idx + 1).join('/');
              if (!node.children.has(part)) {
                node.children.set(part, {kind: isLeaf ? 'file' : 'dir', name: part, path: childPath, children: new Map(), file: {path: childPath, additions: 0, deletions: 0, files: 0}});
              }
              const child = node.children.get(part);
              if (isLeaf) {
                child.kind = 'file';
                child.file = file;
              }
              node = child;
            });
          }
          this.aggregateGitTreeNode(root);
          const rows = [];
          const walk = (node, depth) => {
            const children = Array.from(node.children.values()).sort((a, b) => {
              if (a.kind !== b.kind) return a.kind === 'dir' ? -1 : 1;
              return a.name.localeCompare(b.name);
            });
            for (const child of children) {
              rows.push({key: child.kind + ':' + child.path, kind: child.kind, name: child.name, path: child.path, depth, file: child.file});
              if (child.kind === 'dir') walk(child, depth + 1);
            }
          };
          walk(root, 0);
          return rows;
        },
        aggregateGitTreeNode(node) {
          if (!node || node.kind !== 'dir') return node?.file || {};
          const summary = {path: node.path, code: '', additions: 0, deletions: 0, files: 0};
          for (const child of node.children.values()) {
            const file = child.kind === 'dir' ? this.aggregateGitTreeNode(child) : child.file;
            summary.additions += this.gitAdditions(file);
            summary.deletions += this.gitDeletions(file);
            summary.files += child.kind === 'dir' ? this.gitFileCount(file) : 1;
          }
          node.file = summary;
          return summary;
        },
        gitFileCode(file) { return file.code || file.Code || ''; },
        gitAdditions(file) { return file.additions ?? file.Additions ?? 0; },
        gitDeletions(file) { return file.deletions ?? file.Deletions ?? 0; },
        gitFileCount(file) { return file.files ?? file.Files ?? 0; },
        gitFileStatsText(file) {
          const parts = [];
          const additions = this.gitAdditions(file);
          const deletions = this.gitDeletions(file);
          const files = this.gitFileCount(file);
          if (additions) parts.push('+' + additions);
          if (deletions) parts.push('-' + deletions);
          if (files > 1) parts.push(files + ' files');
          return parts.join(' ');
        },
        gitFileClass(file) {
          const code = this.gitFileCode(file);
          if (code === '??') return 'git-untracked';
          if (code.includes('D')) return 'git-deleted';
          if (code.includes('A')) return 'git-added';
          if (code.includes('M') || code.includes('R') || code.includes('C')) return 'git-modified';
          return '';
        },
        gitCodeBadge(file) {
          const code = this.gitFileCode(file);
          if (code === '??') return 'text-bg-info';
          if (code.includes('D')) return 'text-bg-danger';
          if (code.includes('A')) return 'text-bg-success';
          if (code.includes('M') || code.includes('R') || code.includes('C')) return 'text-bg-warning';
          return 'text-bg-secondary';
        },
        toolIcon(kind) {
          if (kind === 'request_user_input') return 'bi-question-circle';
          if (kind === 'file_read' || kind === 'file_write' || kind === 'file_edit') return 'bi-file-earmark-code';
          if (kind === 'bash' || String(kind || '').startsWith('exec_')) return 'bi-terminal';
          if (kind === 'file_grep' || kind === 'file_glob' || kind === 'web_search') return 'bi-search';
          if (kind === 'web_fetch') return 'bi-globe';
		  if (kind === 'show_media') return 'bi-play-btn';
		  if (kind === 'view_image' || kind === 'show_image') return 'bi-image';
		  if (kind === 'view_pdf') return 'bi-file-earmark-pdf';
		  if (kind === 'offer_file') return 'bi-file-earmark-arrow-down';
		  if (kind === 'present') return 'bi-display';
		  if (String(kind || '') === 'browser' || String(kind || '').startsWith('browser_')) return 'bi-window';
		  if (kind === 'chats') return 'bi-chat-left-text';
		  if (kind === 'milestones' || kind === 'tasks') return 'bi-list-check';
          if (kind === 'chat_send' || kind === 'chat_status') return 'bi-chat-left-text';
          if (kind === 'cron') return 'bi-alarm';
          if (kind === 'memory') return 'bi-journal-bookmark';
          if (kind === 'code_search' || kind === 'lint') return 'bi-code-slash';
          if (kind === 'skill') return 'bi-book';
          if (kind === 'mcp') return 'bi-plug';
          return 'bi-wrench-adjustable';
        },
        toolTitle(tool) { return toolTitleText(tool, this.toolTitleNames()); },
        // toolTitleNames resolves the IDs in tool calls to names the user knows.
        toolTitleNames() {
          return {
            execLabel: id => {
              if (!id) return '';
              const process = this.allExecProcesses().find(p => (p.process_id || p.ProcessID) === id);
              if (process && (process.label || process.Label)) return process.label || process.Label;
              for (const item of this.timeline()) {
                for (const call of item?.content?.tools || []) {
                  if (call.tool !== 'exec_command') continue;
                  const data = toolData(call);
                  if (firstValue(data, ['process_id', 'ProcessID']) === id) return firstValue(data, ['description', 'Description']) || firstValue(toolArgs(call), ['description']) || '';
                }
              }
              return '';
            },
            chatName: id => {
              const chat = this.chatByID(id);
              return chat ? quoted(this.chatTitle(chat)) : '';
            },
            cronLabel: id => {
              if (!id) return '';
              const job = this.cronJobs().find(j => (j.id || j.ID) === id);
              if (job && (job.description || job.Description)) return job.description || job.Description;
              for (const item of this.timeline()) {
                for (const call of item?.content?.tools || []) {
                  if (call.tool !== 'cron' || toolAction(call) !== 'create') continue;
                  if (String(toolResultText(call) || '').includes(' job ' + id + ' ')) return firstValue(toolArgs(call), ['description']) || '';
                }
              }
              return '';
            },
          };
        },
        toolStatusBadge(tool) { return toolStatusBadgeText(tool); },
        toolStatusBadgeClass(tool) { return toolStatusBadgeClassName(tool); },
        toolCallID(tool) { return tool?.tool_call_id || tool?.ToolCallID || ''; },
        toolCancelable(tool) {
          return this.toolCallID(tool) && toolStatus(tool) === 'running';
        },
        cancelTool(tool) {
          const toolCallID = this.toolCallID(tool);
          if (!toolCallID) return;
          this.rpc('cancel_tool', {tool_call_id: toolCallID})
            .catch(err => this.showToast(err.message || 'cancel tool failed'));
        },
        toolCommandInspectable(tool) {
          const kind = String((tool && tool.tool) || '');
          return (kind === 'exec_command' || kind.startsWith('exec_')) && this.toolCommandText(tool) !== '';
        },
        toolCommandText(tool) {
          const args = toolArgs(tool);
          const data = toolData(tool);
          return String(firstValue(args, ['cmd', 'command']) || firstValue(data, ['command', 'Command']) || '').trim();
        },
        toolCommandMeta(tool) {
          const args = toolArgs(tool);
          const data = toolData(tool);
          const rows = [];
          const add = (label, value) => {
            const text = String(value ?? '').trim();
            if (text) rows.push({label, value: text});
          };
          add('workdir', firstValue(args, ['workdir']) || firstValue(data, ['workdir', 'Workdir']));
          add('shell', firstValue(args, ['shell']) || firstValue(data, ['shell', 'Shell']));
          const timeout = timeoutLabel(firstValue(args, ['timeout_ms']) || firstValue(data, ['timeout_ms', 'TimeoutMS']));
          const wait = timeoutLabel(firstValue(args, ['yield_time_ms']) || firstValue(data, ['yield_time_ms', 'YieldTimeMS']));
          add('process id', firstValue(data, ['process_id', 'ProcessID']));
          add('state', firstValue(data, ['state', 'State']));
          add('exit code', firstValue(data, ['exit_code', 'ExitCode']));
          if (timeout) add('timeout', timeout);
          if (wait) add('startup wait', wait);
          for (const key of ['tty', 'login']) {
            const value = args[key] ?? data[key] ?? data[key.charAt(0).toUpperCase() + key.slice(1)];
            if (value !== undefined && value !== null && value !== '') add(key, String(value));
          }
          return rows;
        },
        toolLineBadge(tool) { return toolLineBadgeText(tool); },
        toolLineDetail(tool) { return toolLineDetailText(tool); },
        toolShowsInline(tool) { return toolShowsInline(tool); },
        // openToolInspector shows everything about one tool call: its
        // arguments, the exact command and the whole output or result.
        openToolInspector(tool, item, loadedInFull = false) {
          if (!tool) return;
          const key = String(tool.tool_call_id || '') + '@' + this.timelineItemID(item || {});
          const kind = String(tool.tool || '');
          const args = toolArgs(tool);
          const data = toolData(tool);
          const description = String(firstValue(args, ['description']) || firstValue(data, ['description', 'Description']) || firstValue(args, ['comment']) || firstValue(data, ['comment', 'Comment']) || '').trim();
          const command = this.toolCommandInspectable(tool) ? this.toolCommandText(tool) : '';
          const meta = [{label: 'tool', value: kind || 'tool'}];
          const time = item ? this.formatItemTime(item) : '';
          if (time) meta.push({label: 'time', value: time});
          if (command) {
            meta.push(...this.toolCommandMeta(tool));
          } else {
            meta.push(...toolArgRows(tool));
          }
          let resultHTML = '';
          if (!command) {
            if (tool.result) resultHTML += renderToolResult(tool);
            if (tool.error) resultHTML += renderToolError(tool);
          }
          this.toolInspector = {
            open: true,
            icon: this.toolIcon(kind),
            title: this.toolTitle(tool),
            subtitle: command && description ? '' : (description && description !== this.toolTitle(tool) ? description : ''),
            badge: toolStatusBadgeText(tool),
            badgeClass: toolStatusBadgeClassName(tool),
            meta,
            command,
            output: command ? String(firstValue(data, ['output', 'Output']) || toolResultText(tool) || toolErrorText(tool) || '').trim() : '',
            resultHTML,
            key,
          };
          if (!loadedInFull) this.loadToolInspectorInFull(tool, item, key);
        },
        // The transcript holds long tool output shortened, so the inspector
        // shows what it has at once and then the whole item from the server.
        loadToolInspectorInFull(tool, item, key) {
          const itemID = this.timelineItemID(item || {});
          const chatID = String(item?.chat_id || item?.ChatID || this.activeChatID() || '');
          if (!itemID || !chatID || !tool?.tool_call_id) return;
          this.rpcOn(this.ws, 'timeline_item', {chat_id: chatID, item_id: itemID}).then(full => {
            if (!this.toolInspector.open || this.toolInspector.key !== key) return;
            const fullTool = (full?.content?.tools || []).find(call => call.tool_call_id === tool.tool_call_id);
            if (fullTool) this.openToolInspector(fullTool, full, true);
          }).catch(() => {});
        },
        closeToolInspector() {
          this.toolInspector = {open: false, icon: '', title: '', subtitle: '', badge: '', badgeClass: '', meta: [], command: '', output: '', resultHTML: '', key: ''};
        },
        // The inspector shows the whole result, so it opens the folded lines.
        expandToolInspectorResult(el) {
          el.querySelectorAll('details.tool-result-omitted-details').forEach(details => { details.open = true; });
        },
        toolApprovalPending(tool) {
          return this.toolCallID(tool) && toolStatus(tool) === 'awaiting_approval';
        },
        // toolApprovalTarget names what an approval decides: an MCP call's
        // server/function, or the tool's title.
        toolApprovalTarget(tool) {
          const args = toolArgs(tool);
          if (String(tool?.tool || tool?.Tool || '') === 'mcp' && args.server && args.tool) return args.server + '/' + args.tool;
          return this.toolTitle(tool);
        },
        // toolApprovalDetail is what the call would do, shown before it is
        // approved: an MCP call's arguments, a command, or the other arguments.
        toolApprovalDetail(tool) {
          const args = toolArgs(tool);
          let text = '';
          if (String(tool?.tool || tool?.Tool || '') === 'mcp') {
            try { text = JSON.stringify(JSON.parse(args.arguments_raw || '{}'), null, 2); } catch (_) { text = String(args.arguments_raw || ''); }
            if (text === '{}') text = '';
          } else if (args.command || args.cmd) {
            text = String(args.command || args.cmd);
          } else {
            const rest = {...args};
            delete rest.description;
            if (Object.keys(rest).length) text = JSON.stringify(rest, null, 2);
          }
          return text.length > 6000 ? text.slice(0, 6000) + '\n…' : text;
        },
        // answerApproval answers a pending tool call. scope is "once",
        // "session" (allow the same call for the rest of the session), or
        // "always" (save a rule for the call in Settings > Permissions).
        answerApproval(toolCallID, verb, scope = 'once') {
          if (!toolCallID) return;
          this.rpc(verb, {tool_call_id: toolCallID, scope})
            .catch(err => this.showToast(err.message || verb + ' failed'));
        },
        toolResultHTML(tool) { return renderToolResult(tool); },
        // toolErrorLine is the short failure reason shown inline under a failed
        // tool, so the user sees why it failed without opening the inspector.
        // Bare exit statuses add nothing over the badge, so they are left out.
        toolErrorLine(tool) {
          if (!tool || !tool.error) return '';
          const text = String(toolErrorText(tool) || '').trim();
          if (!text || isBareExitStatus(text)) return '';
          // "canceled" on the row already says it.
          if (normalizedToolStatus(tool).startsWith('cancel') && /\bcancel/i.test(text) && text.length < 80) return '';
          return text;
        },
        // A running tool's live report; the finished result replaces it.
        toolProgressVisible(tool) {
          return toolStatus(tool) === 'running' && !!(tool?.progress || this.toolProgressGoal(tool));
        },
        toolProgressGoal(tool) {
          const args = toolArgs(tool);
          const goal = String(args.goal || '').trim();
          if (!goal) return '';
          return args.start_url ? goal + ' (from ' + args.start_url + ')' : goal;
        },
        toolProgressSteps(tool) {
          return Array.isArray(tool?.progress?.steps) ? tool.progress.steps : [];
        },
        toolProgressCurrent(tool) {
          return String(tool?.progress?.current || '').trim();
        },
        execProcessID(process) { return process?.process_id || process?.ProcessID || ''; },
        execProcessCommand(process) { return process?.command || process?.Command || ''; },
        execProcessState(process) { return String(process?.state || process?.State || '').toLowerCase(); },
        execProcessTerminable(process) { return this.execProcessState(process) === 'running'; },
        execProcessExitCode(process) {
          const value = process?.exit_code ?? process?.ExitCode;
          return value === undefined || value === null ? '' : String(value);
        },
        execProcessTimeout(process) { return timeoutLabel(process?.timeout_ms ?? process?.TimeoutMS); },
        execProcessLabel(process) {
          const id = this.execProcessID(process);
          const state = this.execProcessState(process) || 'unknown';
          const exitCode = this.execProcessExitCode(process);
          return id + ' · ' + (exitCode === '' ? state : state + ' ' + exitCode);
        },
        execProcessClass(process) {
          const state = this.execProcessState(process);
          if (state === 'running') return 'text-bg-primary';
          if (state === 'completed') return 'text-bg-success';
          if (state === 'terminated') return 'text-bg-warning';
          if (state === 'failed' || state === 'lost') return 'text-bg-danger';
          return 'text-bg-secondary';
        },
        execProcessOutput(process) {
          const output = process?.output || process?.Output || '';
          return output || 'No output yet';
        },
        execProcessStream(process) {
          const stream = process?.stream || process?.Stream || [];
          if (Array.isArray(stream) && stream.length > 0) {
            return stream.map(entry => ({
              source: String(entry?.source || entry?.Source || 'output').toLowerCase(),
              text: String(entry?.text ?? entry?.Text ?? ''),
            })).filter(entry => entry.text !== '');
          }
          const output = process?.output || process?.Output || '';
          return output ? [{source: 'output', text: output}] : [];
        },
        execProcessTooltip(process) {
          const lines = [];
          lines.push(this.execProcessCommand(process) || this.execProcessID(process));
          const workdir = process?.workdir || process?.Workdir || '';
          if (workdir) lines.push(workdir);
          lines.push(this.execProcessLabel(process));
          const timeout = this.execProcessTimeout(process);
          if (timeout) lines.push('timeout: ' + timeout);
          const bytes = process?.output_bytes || process?.OutputBytes || 0;
          if (bytes) lines.push(String(bytes) + ' output bytes captured');
          return lines.filter(Boolean).join('\n');
        },
        execProcessByID(processID) {
          processID = String(processID || '').trim();
          if (!processID) return null;
          return this.allExecProcesses().find(process => this.execProcessID(process) === processID) || null;
        },
        openExecProcessConsole(process) {
          const processID = this.execProcessID(process);
          if (!processID) return;
          this.execProcessModal = {open: true, processID};
        },
        closeExecProcessConsole() {
          this.execProcessModal = {open: false, processID: ''};
        },
        execProcessModalProcess() {
          return this.execProcessByID(this.execProcessModal.processID);
        },
        execProcessModalSubtitle() {
          const process = this.execProcessModalProcess();
          if (!process) return this.execProcessModal.processID || 'Process unavailable';
          const label = String(process?.label || '').trim();
          return label ? label + ' · ' + this.processActivityStatus(process).label : this.execProcessLabel(process);
        },
        execProcessModalCommand() {
          const process = this.execProcessModalProcess();
          if (!process) return '';
          return this.execProcessCommand(process) || this.execProcessID(process);
        },
        execProcessModalMeta() {
          const process = this.execProcessModalProcess();
          if (!process) return [];
          const rows = [];
          const add = (label, value) => {
            const text = String(value ?? '').trim();
            if (text) rows.push({label, value: text});
          };
          add('doing', process?.label || '');
          add('process id', this.execProcessID(process));
          add('state', this.execProcessState(process));
          const started = new Date(process?.started_at || '');
          if (!isNaN(started.getTime())) add('started', started.toLocaleString());
          const runtime = activityDuration(this.execProcessElapsed(process, this.activityNow));
          if (runtime) add('runtime', runtime);
          add('exit code', this.execProcessExitCode(process));
          add('workdir', process?.workdir || process?.Workdir || '');
          add('timeout', this.execProcessTimeout(process));
          const bytes = process?.output_bytes || process?.OutputBytes || 0;
          if (bytes) add('output bytes', String(bytes));
          return rows;
        },
        execProcessModalOutput() {
          const process = this.execProcessModalProcess();
          if (!process) return 'Process is no longer available in this chat snapshot.';
          return this.execProcessOutput(process);
        },
        execProcessModalStream() {
          const process = this.execProcessModalProcess();
          return process ? this.execProcessStream(process) : [];
        },
        execProcessStreamClass(entry) {
          if (entry?.source === 'input') return 'exec-process-console-input';
          if (entry?.source === 'stderr') return 'exec-process-console-stderr';
          return 'exec-process-console-process';
        },
        execProcessStreamTitle(entry) {
          if (entry?.source === 'input') return 'Input sent by Koder';
          if (entry?.source === 'stderr') return 'Standard error from process';
          if (entry?.source === 'stdout') return 'Standard output from process';
          return 'Output from terminal process';
        },
        copyExecProcessOutput() {
          const process = this.execProcessModalProcess();
          const output = process ? (process.output || process.Output || this.execProcessModalStream().map(entry => entry.text).join('')) : '';
          return this.copyText(output, 'Copied process output');
        },
        terminateExecProcess(process) {
          const processID = this.execProcessID(process);
          if (!processID || !this.execProcessTerminable(process)) return;
          this.rpc('terminate_exec_process', {chat_id: this.activeChatID(), process_id: processID}).catch(err => this.showToast(err.message || 'terminate process failed'));
        },
        noticeIcon(content) { return noticeIcon(content); },
        noticeLevel(content) { return noticeLevel(content); },
        noticeText(content) { return noticeText(content); },
        noticeDetail(content) { return noticeDetail(content); },
        lintText(content) { return lintText(content); },
        lintFiles(content) { return lintFiles(content); },
        compactionSummary(item) { return compactionSummary(item); },
        compactionStatusLabel(item) { return compactionStatusLabel(item); },
        compactionStatusClass(item) { return compactionStatusClassName(item); },
        compactionTrigger(item) { return compactionTrigger(item); },
        attachmentName(attachment) { return attachment?.name || attachment?.Name || 'image'; },
        // attachmentThumbURL is where an image attachment's thumbnail loads
        // from: the pasted file while it is a draft, the session once sent.
        attachmentThumbURL(attachment, sessionID = '') {
          const mime = String(attachment?.mime || attachment?.MIME || '').toLowerCase();
          const id = String(attachment?.id || attachment?.ID || '');
          if (!mime.startsWith('image/') || !id) return '';
          if (composerPreviews.has(id)) return composerPreviews.get(id);
          return sessionID ? '/api/attachments/session/' + encodeURIComponent(sessionID) + '/' + encodeURIComponent(id) : '';
        },
        releaseComposerPreviews(attachments) {
          for (const attachment of attachments || []) {
            const id = String(attachment?.id || attachment?.ID || '');
            if (composerPreviews.has(id)) URL.revokeObjectURL(composerPreviews.get(id));
            composerPreviews.delete(id);
          }
        },
        attachmentIcon(attachment) {
          const mime = String(attachment?.mime || attachment?.MIME || '').toLowerCase();
          if (mime.startsWith('image/')) return 'bi-image';
          if (mime === 'application/pdf') return 'bi-filetype-pdf';
          return 'bi-paperclip';
        },
        resizeComposer() {
          const el = this.$refs.composerInput; if (!el) return;
          const maxHeight = Math.floor((window.innerHeight || 800) * 0.2);
          el.style.height = 'auto';
          const nextHeight = Math.min(el.scrollHeight, maxHeight);
          el.style.height = nextHeight + 'px';
          el.style.overflowY = el.scrollHeight > maxHeight ? 'auto' : 'hidden';
        },
        onComposerInput() { this.resizeComposer(); this.updateCompletions(); },
        onComposerPaste(ev) {
          const items = Array.from(ev.clipboardData?.items || []);
          const imageItems = items.filter(item => item.kind === 'file' && String(item.type || '').startsWith('image/'));
          if (imageItems.length === 0) {
            this.insertComposerText(ev.clipboardData?.getData('text/plain') || '');
            return;
          }
          imageItems.forEach(item => {
            const file = item.getAsFile();
            if (file) this.uploadComposerImage(file);
          });
        },
        insertComposerText(text) {
          if (!text) return;
          const el = this.$refs.composerInput;
          const start = el ? el.selectionStart ?? this.draft.length : this.draft.length;
          const end = el ? el.selectionEnd ?? start : start;
          this.draft = this.draft.slice(0, start) + text + this.draft.slice(end);
          const cursor = start + text.length;
          this.$nextTick(() => { if (el) { el.focus(); el.setSelectionRange(cursor, cursor); } this.resizeComposer(); this.updateCompletions(); });
        },
        uploadComposerImage(file) {
          const form = new FormData();
          form.append('image', file, file.name || 'clipboard.png');
          const preview = URL.createObjectURL(file);
          fetch('/api/attachments/clipboard-image', {method: 'POST', body: form})
            .then(resp => {
              if (!resp.ok) return resp.text().then(text => { throw new Error(text || resp.statusText); });
              return resp.json();
            })
            .then(draft => {
              composerPreviews.set(String(draft?.id || draft?.ID || ''), preview);
              this.composerAttachments = [...this.composerAttachments, draft];
              this.showToast('Attached ' + this.attachmentName(draft));
            })
            .catch(err => {
              URL.revokeObjectURL(preview);
              this.showToast(err.message || 'image paste failed');
            });
        },
        removeComposerAttachment(attachment) {
          const id = attachment?.id || attachment?.ID;
          this.releaseComposerPreviews([attachment]);
          this.composerAttachments = this.composerAttachments.filter(item => (item.id || item.ID) !== id);
        },
        queueItemID(item) { return item?.ID || item?.id || ''; },
        queueItemOrigin(item) { return String(item?.Origin || item?.origin || item?.Source || item?.source || 'user').toLowerCase(); },
        queueItemDelivery(item) {
          const delivery = String(item?.Delivery || item?.delivery || '').toLowerCase();
          if (delivery) return delivery;
          const kind = String(item?.Kind || item?.kind || '').toLowerCase();
          if (kind === 'steer') return 'turn_boundary';
          if (kind === 'continue') return 'continue';
          return 'next_turn';
        },
        queueItemKind(item) {
          const origin = this.queueItemOrigin(item).replaceAll('_', ' ');
          const delivery = this.queueItemDelivery(item);
          if (delivery === 'turn_boundary') return origin === 'user' ? 'steer' : origin;
          if (delivery === 'continue') return 'continue';
          return origin === 'user' ? 'queued' : origin;
        },
        queueItemKindToggleTitle(item) {
          const delivery = this.queueItemDelivery(item);
          if (delivery === 'turn_boundary') return 'Convert steer to a queued message';
          if (delivery === 'next_turn') return 'Convert queued message to steer';
          return 'Message type cannot be changed';
        },
        queueItemText(item) { return String(item?.Text || item?.text || item?.Note || item?.note || ''); },
        queueItemPreview(item) {
          const text = this.queueItemText(item).replace(/\s+/g, ' ').trim();
          if (text) return text;
          const count = this.queueAttachmentCount(item);
          if (count > 0) return count + ' attachment' + (count === 1 ? '' : 's');
          return this.queueItemKind(item);
        },
        queueItemTooltip(item) {
          const parts = [this.queueItemKind(item)];
          const text = this.queueItemText(item).trim();
          if (text) parts.push(text);
          const count = this.queueAttachmentCount(item);
          if (count > 0) parts.push(count + ' attachment' + (count === 1 ? '' : 's'));
          return parts.join('\n');
        },
        queueItemAttachments(item) { return item?.Attachments || item?.attachments || []; },
        queueAttachmentCount(item) { return this.queueItemAttachments(item).length; },
        queueAttachmentDraft(attachment) {
          return {
            id: attachment?.id || attachment?.ID || '',
            ID: attachment?.ID || attachment?.id || '',
            name: attachment?.name || attachment?.Name || '',
            Name: attachment?.Name || attachment?.name || '',
            mime: attachment?.mime || attachment?.MIME || '',
            MIME: attachment?.MIME || attachment?.mime || '',
            path: attachment?.path || attachment?.Path || '',
            Path: attachment?.Path || attachment?.path || '',
            size: attachment?.size || attachment?.Size || 0,
            Size: attachment?.Size || attachment?.size || 0,
            source: attachment?.source || attachment?.Source || '',
            Source: attachment?.Source || attachment?.source || '',
            original: attachment?.original || attachment?.Original || '',
            Original: attachment?.Original || attachment?.original || ''
          };
        },
        setActiveQueue(items) {
          const id = String(this.activeChatID() || '');
          if (!id) return;
          const snapshots = {...(this.state.snapshots || this.state.Snapshots || {})};
          const snapshot = {...(snapshots[id] || snapshots[String(id)] || this.state.snapshot || this.state.Snapshot || {})};
          snapshot.QueuedInputs = items.slice();
          snapshot.queued_inputs = items.slice();
          snapshots[id] = snapshot;
          snapshots[String(id)] = snapshot;
          this.state.snapshots = snapshots;
          this.state.Snapshots = snapshots;
          this.state.snapshot = snapshot;
          this.state.Snapshot = snapshot;
        },
        deleteQueueItem(item) {
          const id = this.queueItemID(item);
          if (!id) return;
          const previous = this.activeQueue().slice();
          this.setActiveQueue(previous.filter(existing => this.queueItemID(existing) !== id));
          this.rpc('delete_queue_item', {id}).catch(err => {
            this.showToast(err.message);
            this.setActiveQueue(previous);
          });
        },
        toggledQueueItemKind(item) {
          const delivery = this.queueItemDelivery(item);
          if (delivery === 'turn_boundary') {
            return {...item, Kind: 'queued', kind: 'queued', Delivery: 'next_turn', delivery: 'next_turn'};
          }
          if (delivery === 'next_turn') {
            return {...item, Kind: 'steer', kind: 'steer', Delivery: 'turn_boundary', delivery: 'turn_boundary'};
          }
          return item;
        },
        toggleQueueItemKind(item) {
          const id = this.queueItemID(item);
          if (!id) return;
          const previous = this.activeQueue().slice();
          const updated = previous.map(existing => this.queueItemID(existing) === id ? this.toggledQueueItemKind(existing) : existing);
          this.setActiveQueue(updated);
          this.rpc('toggle_queue_item_kind', {id}).catch(err => {
            this.showToast(err.message);
            this.setActiveQueue(previous);
          });
        },
        moveQueueItemToComposer(item) {
          const text = this.queueItemText(item);
          if (text) {
            const prefix = this.draft.trim() ? this.draft.replace(/\s+$/, '') + '\n' : '';
            this.draft = prefix + text;
          }
          const attachments = this.queueItemAttachments(item).map(attachment => this.queueAttachmentDraft(attachment));
          if (attachments.length > 0) this.composerAttachments = [...this.composerAttachments, ...attachments];
          this.deleteQueueItem(item);
          this.$nextTick(() => { const el = this.$refs.composerInput; if (el) { el.focus(); el.setSelectionRange(this.draft.length, this.draft.length); } this.resizeComposer(); });
        },
        sendQueueItemNow(item) {
          const id = this.queueItemID(item);
          if (!id) return;
          const previous = this.activeQueue().slice();
          const promoted = {...item, Kind: 'queued', kind: 'queued', Delivery: 'next_turn', delivery: 'next_turn'};
          this.setActiveQueue([promoted, ...previous.filter(existing => this.queueItemID(existing) !== id)]);
          this.rpc('send_queue_item_now', {id}).catch(err => {
            this.showToast(err.message);
            this.setActiveQueue(previous);
          });
        },
        abortAndSendQueueItemNow(item) {
          const id = this.queueItemID(item);
          if (!id) return;
          const previous = this.activeQueue().slice();
          const promoted = {...item, Kind: 'queued', kind: 'queued', Delivery: 'next_turn', delivery: 'next_turn'};
          this.setActiveQueue([promoted, ...previous.filter(existing => this.queueItemID(existing) !== id)]);
          this.rpc('abort_and_send_queue_item_now', {id}).catch(err => {
            this.showToast(err.message);
            this.setActiveQueue(previous);
          });
        },
        toggleComposerSendMenu() {
          this.composerSendMenuOpen = !this.composerSendMenuOpen;
          this.reportClientStateSoon();
        },
        setComposerDefaultSteer(steer) {
          this.composerDefaultSteer = !!steer;
          writePreference('composerDefaultSend', this.composerDefaultSteer ? 'steer' : 'queue');
        },
        closeComposerSendMenu() {
          if (!this.composerSendMenuOpen) return;
          this.composerSendMenuOpen = false;
          this.reportClientStateSoon();
        },
        startQueueDrag(ev, id) {
          if (!id) return;
          this.dragQueueID = id;
          if (ev.dataTransfer) {
            ev.dataTransfer.effectAllowed = 'move';
            ev.dataTransfer.setData('text/plain', id);
          }
        },
        overQueueDrag(ev, id) {
          const sourceID = this.dragQueueID || (ev.dataTransfer && ev.dataTransfer.getData('text/plain')) || '';
          if (!sourceID || sourceID === id) return;
          if (ev.dataTransfer) ev.dataTransfer.dropEffect = 'move';
        },
        dropQueue(ev, targetID) {
          const sourceID = this.dragQueueID || (ev.dataTransfer && ev.dataTransfer.getData('text/plain')) || '';
          this.dragQueueID = '';
          if (!sourceID || !targetID || sourceID === targetID) return;
          const items = this.activeQueue().slice();
          const from = items.findIndex(item => this.queueItemID(item) === sourceID);
          const to = items.findIndex(item => this.queueItemID(item) === targetID);
          if (from < 0 || to < 0) return;
          const [moved] = items.splice(from, 1);
          items.splice(to, 0, moved);
          const previous = this.activeQueue().slice();
          this.setActiveQueue(items);
          this.rpc('reorder_queue', {ids: items.map(item => this.queueItemID(item))}).catch(err => {
            this.showToast(err.message);
            this.setActiveQueue(previous);
          });
        },
        endQueueDrag() { this.dragQueueID = ''; },
        onComposerKeydown(ev) {
          if (this.completion.items.length > 0) {
            if (ev.key === 'ArrowDown' || ev.key === 'ArrowUp') {
              ev.preventDefault();
              this.completion.selected = Math.max(0, Math.min(this.completion.items.length - 1, this.completion.selected + (ev.key === 'ArrowDown' ? 1 : -1)));
              this.scrollCompletionIntoView();
              return;
            }
            if (ev.key === 'Tab' || ev.key === 'Enter') { ev.preventDefault(); this.acceptCompletion(this.completion.selected); return; }
            if (ev.key === 'Escape') { ev.preventDefault(); this.clearCompletions(); return; }
          }
          if (ev.key === 'Enter' && (ev.metaKey || ev.ctrlKey || ev.altKey)) { ev.preventDefault(); this.send({steer: !this.composerDefaultSteer}); return; }
          if (ev.key === 'Enter' && !ev.shiftKey) { ev.preventDefault(); this.send(); }
        },
        onComposerKeyup(ev) {
          if (['ArrowDown', 'ArrowUp', 'Tab', 'Enter', 'Escape'].includes(ev.key)) return;
          this.updateCompletions();
        },
        scrollCompletionIntoView() {
          this.$nextTick(() => {
            const menu = this.$refs.completionMenu;
            const item = menu?.querySelector('.active');
            if (!item) return;
            const bounds = menu.getBoundingClientRect();
            const row = item.getBoundingClientRect();
            const top = bounds.top + menu.clientTop;
            const bottom = top + menu.clientHeight;
            // Move only the popup, not the transcript or the page.
            if (row.top < top) menu.scrollTop -= top - row.top;
            else if (row.bottom > bottom) menu.scrollTop += row.bottom - bottom;
          });
        },
        updateCompletions() {
          const el = this.$refs.composerInput; if (!el) return;
          const cursor = el.selectionStart ?? this.draft.length;
          const seq = ++this.completionSeq;
          this.rpc('composer_completions', {
            text: this.draft,
            cursor,
            session_id: this.currentSessionID(),
            chat_id: String(this.activeChatID() || ''),
          }).then(result => {
            if (seq !== this.completionSeq) return;
            const items = result.items || [];
            this.completion = {kind: result.kind || '', query: result.query || '', start: result.start || 0, end: result.end || cursor, items, selected: 0};
            this.$nextTick(() => { if (this.$refs.completionMenu) this.$refs.completionMenu.scrollTop = 0; });
          }).catch(() => this.clearCompletions());
        },
        clearCompletions() { this.completion = {kind: '', query: '', start: 0, end: 0, items: [], selected: 0}; },
        acceptCompletion(index) {
          const item = this.completion.items[index]; if (!item) return;
          const before = this.draft.slice(0, this.completion.start);
          const after = this.draft.slice(this.completion.end);
          const insert = item.insert_text || item.label || '';
          this.draft = before + insert + after;
          const cursor = before.length + insert.length;
          this.clearCompletions();
          this.$nextTick(() => { const el = this.$refs.composerInput; if (el) { el.focus(); el.setSelectionRange(cursor, cursor); } this.resizeComposer(); });
        },
        send(options = {}) {
          this.closeComposerSendMenu();
          const text = this.draft.trim();
          const attachments = this.composerAttachments.slice();
          if (!text && attachments.length === 0) return;
          if (text && attachments.length === 0 && this.handleSlash(text)) {
            this.draft = '';
            this.clearCompletions();
            this.clearComposerDraftStorage();
            this.$nextTick(() => this.resizeComposer());
            return;
          }
          this.preserveComposerDraftDuringSend = true;
          this.draft = '';
          this.composerAttachments = [];
          this.clearCompletions();
          this.writeComposerDraftPayload(text, attachments);
          this.$nextTick(() => this.resizeComposer());
          const steer = options.steer ?? this.composerDefaultSteer;
          this.rpc('send_prompt', {text, attachments, steer: !!steer})
            .then(() => { this.preserveComposerDraftDuringSend = false; this.clearComposerDraftStorage(); this.releaseComposerPreviews(attachments); })
            .catch(() => { this.preserveComposerDraftDuringSend = false; this.draft = text; this.composerAttachments = attachments; });
        },
        handleSlash(text) {
          if (text === '/permissions') { this.openAccessDialog(); return true; }
          if (text === '/compact' || text.startsWith('/compact ')) { this.rpc('compact', {instructions: text.slice('/compact'.length).trim()}); return true; }
          if (text === '/chat new') { this.newChat(); return true; }
          if (text === '/model') { this.openModelDialog(); return true; }
          if (text === '/providers') { this.openProviderDialog(); return true; }
          if (text === '/sessions') { this.openSessionDialog(); return true; }
          if (text === '/settings') { this.openSettingsDialog(); return true; }
          if (text.startsWith('/')) { this.error = 'Unknown web command: ' + text; return true; }
          return false;
        },
        switchChat(id, ev) {
          if (!id) return;
          if (this.shouldOpenInNewTab(ev)) {
            this.openURLInNewTab(this.chatURL(id));
            return;
          }
          const target = String(id || '').trim();
          if (!target || target === String(this.activeChatID() || '')) return;
          this.beginSwitchingChat(target);
          this.rpc('switch_chat', {chat_id: target}).then(s => { this.applyState(s, {scrollToBottom: true}); this.writeSelectedChat(); this.syncActiveChatURL(); this.closeMobileSidebar(); this.checkActiveModelAvailability(); }).catch(err => { this.clearSwitchingChat(); this.showToast(err.message); });
        },
        beginSwitchingChat(id) {
          const chat = this.chatByID(id);
          this.switchingChat = {active: true, id, title: chat ? this.chatTitle(chat) : 'Loading chat', startedAt: Date.now()};
          this.reportClientStateSoon();
        },
        clearSwitchingChat() {
          if (!this.switchingChat.active) return;
          this.switchingChat = {active: false, id: '', title: '', startedAt: 0};
          this.reportClientStateSoon();
        },
        openWorktrees() {
          this.worktreeManager = {open: true, busy: true, error: '', items: []};
          this.rpc('worktrees', {}).then(items => { this.worktreeManager.items = items || []; this.worktreeManager.busy = false; }).catch(err => { this.worktreeManager.error = err.message; this.worktreeManager.busy = false; });
        },
        cleanupWorktree(item) {
          this.worktreeManager.busy = true; this.worktreeManager.error = '';
          this.rpc('worktrees', {operation: 'cleanup', chat_id: item.chat_id}).then(() => this.rpc('worktrees', {})).then(items => { this.worktreeManager.items = items || []; this.worktreeManager.busy = false; }).catch(err => { this.worktreeManager.error = err.message; this.worktreeManager.busy = false; });
        },
		openChatCreator() {
		  this.newChatMenuOpen = false;
		  this.chatCreator = {open: true, loading: true, busy: false, error: '', backends: [], draft: {isolation: '', title: '', backend: 'koder', workflow_role: 'orchestrator', interaction_mode: 'text', provider_id: '', model_id: '', permission_profile: '', milestone_key: '', task_ref: '', tool_states: {}}};
		  this.rpc('chat_backends', {}).then(backends => {
			this.chatCreator.backends = Array.isArray(backends) ? backends : [];
			this.configureChatCreatorInheritedModel();
			this.chatCreator.backends.forEach(backend => (backend.additional_tools || []).forEach(tool => { this.chatCreator.draft.tool_states[tool.id] = true; }));
			this.chatCreator.loading = false;
		  }).catch(err => { this.chatCreator.loading = false; this.chatCreator.error = err.message; });
		},
		configureChatCreatorInheritedModel() {
		  const backend = this.chatCreatorBackend();
		  const chat = this.activeChat();
		  if (!backend || !chat || String(chat.Backend || chat.backend || 'koder') !== backend.id) return;
		  const provider = this.activeProvider();
		  const modelID = this.activeModel();
		  if (!provider || !modelID || (backend.models || []).some(model => String(model.provider_id || '') === provider && String(model.id || '') === modelID)) return;
		  const replacement = (backend.models || []).find(model => model.default) || backend.models?.[0];
		  if (replacement) {
			this.chatCreator.draft.provider_id = String(replacement.provider_id || '');
			this.chatCreator.draft.model_id = String(replacement.id || '');
		  }
		  this.chatCreator.error = `The session model ${provider} / ${modelID} is no longer available. Choose a replacement; the system default is selected.`;
		},
		checkActiveModelAvailability() {
		  const chat = this.activeChat();
		  if (!chat || String(chat.Backend || chat.backend || 'koder') !== 'koder') return;
		  const provider = this.activeProvider();
		  const modelID = this.activeModel();
		  this.rpc('chat_backends', {}).then(backends => {
			const backend = (backends || []).find(item => item.id === 'koder');
			if (backend && (backend.models || []).length && !(backend.models || []).some(model => String(model.provider_id || '') === provider && String(model.id || '') === modelID)) {
			  this.showToast(`The model ${provider} / ${modelID} is no longer available. Choose another model.`);
			  this.openModelDialog();
			}
		  }).catch(() => {});
		},
		closeChatCreator() { if (!this.chatCreator.busy) this.chatCreator.open = false; },
		chatCreatorBackend(id = this.chatCreator.draft.backend) { return (this.chatCreator.backends || []).find(item => item.id === id) || null; },
		selectChatBackend(id) {
		  const backend = this.chatCreatorBackend(id);
		  if (!backend || !backend.available) return;
		  this.chatCreator.draft.backend = id;
		  this.chatCreator.draft.provider_id = '';
		  this.chatCreator.draft.model_id = '';
		  (backend.additional_tools || []).forEach(tool => { if (!(tool.id in this.chatCreator.draft.tool_states)) this.chatCreator.draft.tool_states[tool.id] = true; });
		},
		chatCreatorRoleOptions() { return [{id: 'orchestrator', label: 'Orchestrator', help: 'Coordinates work and other chats'}, {id: 'planning', label: 'Planning', help: 'Plans milestones and tasks'}, {id: 'execution', label: 'Execution', help: 'Implements a focused objective'}, {id: 'general', label: 'General', help: 'A flexible conversation'}]; },
		chatCreatorPermissionProfiles() { return this.chatCreatorBackend()?.permission_profiles || []; },
		chatCreatorModels() { return this.chatCreatorBackend()?.models || []; },
		chatCreatorModelValue() { return JSON.stringify([this.chatCreator.draft.provider_id || '', this.chatCreator.draft.model_id || '']); },
		setChatCreatorModelValue(value) {
		  let pair = ['', '']; try { pair = JSON.parse(value); } catch (_) {}
		  this.chatCreator.draft.provider_id = String(pair[0] || ''); this.chatCreator.draft.model_id = String(pair[1] || '');
		},
		chatCreatorInheritedModelLabel() {
		  const provider = this.activeProvider();
		  const model = this.activeModel();
		  return provider && model ? `Automatic — ${provider} / ${model}` : 'Automatic model assignment';
		},
		externalToolChoices() { return this.chatCreatorBackend(this.chatCreator.draft.backend)?.additional_tools || []; },
		chatBackendIcon(backend, fallback) { return {codex: 'bi-terminal', claude: 'bi-asterisk'}[backend] || fallback; },
		createChatFromDraft() {
		  const draft = this.chatCreator.draft;
		  const backend = this.chatCreatorBackend(draft.backend);
		  if (!backend?.available) { this.chatCreator.error = backend?.detail || 'Selected backend is unavailable'; return; }
		  this.chatCreator.busy = true; this.chatCreator.error = '';
		  const payload = {...draft, title: String(draft.title || '').trim()};
          if (!payload.isolation) delete payload.isolation;
		  if (draft.workflow_role !== 'execution') { payload.milestone_key = ''; payload.task_ref = ''; }
		  if (draft.backend === 'koder') payload.tool_states = {};
		  this.rpc('new_chat', payload).then(s => { this.chatCreator.open = false; this.chatCreator.busy = false; this.applyState(s, {scrollToBottom: true}); this.writeSelectedChat(); this.syncActiveChatURL(); this.closeMobileSidebar(); }).catch(err => { this.chatCreator.busy = false; this.chatCreator.error = err.message; });
		},
		newChat(role = 'normal') { this.openChatCreator(); if (role === 'voice') this.chatCreator.draft.interaction_mode = 'voice'; },
		toggleNewChatMenu(event) {
		  if (this.newChatMenuOpen) { this.newChatMenuOpen = false; return; }
		  const rect = event?.currentTarget?.getBoundingClientRect?.();
		  if (rect) this.newChatMenuPosition = {top: Math.round(rect.bottom + 6) + 'px', right: Math.max(8, Math.round(window.innerWidth - rect.right)) + 'px'};
		  this.newChatMenuOpen = true;
		},
		chatBackend(chat) { return String(chat.backend || chat.Backend || 'koder'); },
		chatTypeIcon(chat) { if (this.chatArchived(chat)) return 'bi-archive'; if ((chat.interaction_mode || chat.InteractionMode) === 'voice' || (chat.workflow_role || chat.WorkflowRole) === 'voice') return 'bi-mic-fill'; return this.chatBackendIcon(this.chatBackend(chat), 'bi-chat-left-text'); },
        renameChat(chat) {
          const id = this.chatID(chat);
          if (!id) return;
          const current = this.chatTitle(chat);
          const title = window.prompt('Rename chat', current);
          if (title === null) return;
          const next = String(title || '').trim();
          if (!next) {
            this.showToast('Chat title is required');
            return;
          }
          if (next === current) return;
          this.rpc('rename_chat', {chat_id: id, title: next})
            .then(s => {
              this.applyState(s);
              this.writeSelectedChat();
              this.syncActiveChatURL();
            })
            .catch(err => this.showToast(err.message));
        },
        startChatDrag(ev, id) {
          if (!id) return;
          this.dragChatID = id;
          if (ev.dataTransfer) {
            ev.dataTransfer.effectAllowed = 'move';
            ev.dataTransfer.setData('text/plain', id);
          }
        },
        overChatDrag(ev, id) {
          const sourceID = this.dragChatID || (ev.dataTransfer && ev.dataTransfer.getData('text/plain')) || '';
          if (!sourceID || sourceID === id) return;
          if (ev.dataTransfer) ev.dataTransfer.dropEffect = 'move';
        },
        dropChat(ev, targetID) {
          const sourceID = this.dragChatID || (ev.dataTransfer && ev.dataTransfer.getData('text/plain')) || '';
          this.dragChatID = '';
          if (!sourceID || !targetID || sourceID === targetID) return;
          const allChats = (this.state.chats || this.state.Chats || []).slice();
          const chats = this.visibleChats().slice();
          const from = chats.findIndex(chat => this.chatID(chat) === sourceID);
          const to = chats.findIndex(chat => this.chatID(chat) === targetID);
          if (from < 0 || to < 0) return;
          const [moved] = chats.splice(from, 1);
          chats.splice(to, 0, moved);
          const visibleIDs = new Set(chats.map(chat => this.chatID(chat)));
          const orderedIDs = chats.map(chat => this.chatID(chat));
          allChats.forEach(chat => {
            const id = this.chatID(chat);
            if (!visibleIDs.has(id)) orderedIDs.push(id);
          });
          const previousChats = allChats.slice();
          this.state.chats = [...chats, ...allChats.filter(chat => !visibleIDs.has(this.chatID(chat)))];
          this.state.Chats = this.state.chats;
          this.rpc('reorder_chats', {chat_ids: orderedIDs})
            .catch(err => {
              this.showToast(err.message);
              this.state.chats = previousChats;
              this.state.Chats = previousChats;
            });
        },
        endChatDrag() { this.dragChatID = ''; },
        async archiveChat(chat) {
          const id = this.chatID(chat);
          if (!id || !await this.requestConfirmation({title: 'Archive this chat?', message: 'This chat will move out of the active list.', confirmLabel: 'Archive'})) return;
          this.rpc('archive_chat', {chat_id: id, archived: true}).then(s => { this.applyState(s, {scrollToBottom: true}); this.writeSelectedChat(); this.syncActiveChatURL(); }).catch(err => this.showToast(err.message));
        },
        restoreChat(chat) {
          const id = this.chatID(chat);
          if (!id) return;
          this.rpc('archive_chat', {chat_id: id, archived: false}).then(s => { this.applyState(s); this.writeSelectedChat(); this.syncActiveChatURL(); }).catch(err => this.showToast(err.message));
        },
        async deleteChat(chat) {
          const id = this.chatID(chat);
          if (!id || !await this.requestConfirmation({title: 'Delete chat?', message: 'Delete this chat and its history? This cannot be undone.', confirmLabel: 'Delete', danger: true})) return;
          this.rpc('delete_chat', {chat_id: id}).then(s => { this.applyState(s, {scrollToBottom: true}); this.writeSelectedChat(); this.syncActiveChatURL(); }).catch(err => this.showToast(err.message));
        },
        openObservabilityPanel() {
          this.showObservability = true;
          this.reportClientStateSoon();
        },
        closeObservabilityPanel() {
          this.showObservability = false;
          this.reportClientStateSoon();
        },
        websocketAgeLabel() {
          if (!this.lastWSMessageAt) return 'none';
          const seconds = Math.max(0, Math.round((Date.now() - this.lastWSMessageAt) / 1000));
          return seconds + 's ago';
        },
        formatBytes(value) {
          const bytes = Number(value) || 0;
          if (bytes < 1024) return bytes + ' B';
          if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(bytes < 10 * 1024 ? 1 : 0) + ' KB';
          return (bytes / (1024 * 1024)).toFixed(1) + ' MB';
        },
        observabilityRows() {
          return [
            {label: 'Connection', value: this.connectionLabel()},
            {label: 'Last websocket', value: this.websocketAgeLabel() + ' / ' + this.formatBytes(this.lastWSMessageBytes || 0)},
            {label: 'Session', value: this.currentSessionID() || '-'},
            {label: 'Chat', value: (this.activeChatID() || '-') + ' / ' + this.statusText()},
            {label: 'Model', value: [this.activeProvider(), this.activeModel()].filter(Boolean).join(' / ') || '-'},
            {label: 'Queue', value: String(this.activeQueue().length) + ' queued / ' + String(this.approvals().length) + ' approvals'},
            {label: 'Exec tools', value: String(this.runningExecProcessCount()) + ' running / ' + String(this.execProcessCount()) + ' total'},
            {label: 'Tokens', value: this.activeTokenUsageLabel() + ' / cached ' + this.activeCachedTokenLabel()},
            {label: 'Last error', value: this.error || '-'}
          ];
        },
        openCleanupDialog() {
          this.cleanupDialog.open = true;
          this.cleanupDialog.error = '';
        },
        closeCleanupDialog() {
          if (this.cleanupDialog.busy) return;
          this.cleanupDialog.open = false;
          this.cleanupDialog.error = '';
        },
        cleanupStatusOptions() {
          return [
            {key: 'idle', label: 'Idle'},
            {key: 'completed', label: 'Completed'},
            {key: 'cancelled', label: 'Cancelled'},
            {key: 'error', label: 'Error'}
          ];
        },
        cleanupCandidates() {
          const selected = this.cleanupDialog.statuses || {};
          return (this.state.chats || this.state.Chats || []).filter(chat => {
            if (this.chatArchived(chat)) return false;
            return !!selected[this.chatStatusValue(chat)];
          });
        },
        cleanupCandidateSummary() {
          const count = this.cleanupCandidates().length;
          return count + ' chat' + (count === 1 ? '' : 's') + ' will be archived';
        },
        async runChatCleanup() {
          const candidates = this.cleanupCandidates();
          if (!candidates.length || !await this.requestConfirmation({title: 'Archive matching chats?', message: 'Archive ' + candidates.length + ' matching chat' + (candidates.length === 1 ? '' : 's') + '?', confirmLabel: 'Archive'})) return;
          this.cleanupDialog.busy = true;
          this.cleanupDialog.error = '';
          try {
            let latest = null;
            for (const chat of candidates) latest = await this.rpc('archive_chat', {chat_id: this.chatID(chat), archived: true});
            if (latest) {
              this.applyState(latest, {scrollToBottom: true});
              this.writeSelectedChat();
              this.syncActiveChatURL();
            }
            this.cleanupDialog.open = false;
            this.showToast('Archived ' + candidates.length + ' chat' + (candidates.length === 1 ? '' : 's'));
          } catch (err) {
            this.cleanupDialog.error = err.message || 'Cleanup failed';
          } finally {
            this.cleanupDialog.busy = false;
          }
        },
        showToast(message) {
          this.toast = message || '';
          if (this.toastTimer) clearTimeout(this.toastTimer);
          this.toastTimer = setTimeout(() => { this.toast = ''; this.toastTimer = null; }, 4500);
        },
        requestConfirmation(options = {}) {
          if (this.confirmationResolver) this.confirmationResolver(false);
          this.confirmationDialog = {
            open: true,
            title: String(options.title || 'Confirm action'),
            message: String(options.message || ''),
            confirmLabel: String(options.confirmLabel || 'Confirm'),
            danger: !!options.danger,
          };
          this.reportClientStateSoon();
          return new Promise(resolve => { this.confirmationResolver = resolve; });
        },
        resolveConfirmation(confirmed) {
          if (!this.confirmationDialog.open) return;
          const resolve = this.confirmationResolver;
          this.confirmationResolver = null;
          this.confirmationDialog = {open: false, title: '', message: '', confirmLabel: 'Confirm', danger: false};
          this.reportClientStateSoon();
          if (resolve) resolve(!!confirmed);
        },
        async openBrowserVoice() {
          const chatID = String(this.activeChatID() || '').trim();
          if (!chatID) {
            this.showToast('Select a chat first');
            return;
          }
          this.talkChatID = chatID;
          this.browserVoice = {...this.browserVoice, open: true};
		  if (this.browserVoice.mode === 'vad' && !this.browserVoice.active) await this.startBrowserVoice();
        },
		async refreshVoiceChatPresence() {
		  if (!this.connected || !this.voiceChatMode()) {
			this.voicePresence = {occupied: false, owned_by_browser: false, device_kind: '', started_at: ''};
			return;
		  }
		  try {
			this.voicePresence = await this.rpc('voice_chat_presence', {chat_id: String(this.activeChatID() || '')});
		  } catch (_) {}
		},
		voiceOccupiedByOther() { return !!this.voicePresence.occupied && !this.voicePresence.owned_by_browser; },
		voicePresenceLabel() {
		  if (this.voiceOccupiedByOther()) return this.voicePresence.device_kind === 'phone' ? 'Active on phone' : 'Active in another browser';
		  if (this.browserVoice.active) return this.browserVoiceStatusLabel();
		  return this.browserVoice.mode === 'vad' ? 'Voice activation ready' : 'Hold to talk';
		},
        async startBrowserVoice() {
          if (this.browserVoice.active) return;
		  await this.refreshVoiceChatPresence();
		  if (this.voiceOccupiedByOther()) {
			this.showToast(this.voicePresenceLabel());
			return;
		  }
          if (!window.KoderBrowserVoice?.BrowserVoiceClient) {
            this.browserVoice = {...this.browserVoice, error: 'Browser voice support failed to load'};
            return;
          }
          const sessionID = this.currentSessionID();
          const chatID = String(this.activeChatID() || '').trim();
          const client = new window.KoderBrowserVoice.BrowserVoiceClient({
            sessionID,
            chatID,
			mode: this.browserVoice.mode,
            ticketProvider: () => this.rpc('browser_voice_ticket', {}),
            onLevel: level => { this.browserVoice = {...this.browserVoice, level}; },
            onEvent: (type, payload) => this.handleBrowserVoiceEvent(type, payload),
          });
          this.browserVoiceClient = client;
		  const keepOpen = this.browserVoice.open;
		  this.browserVoice = {...this.browserVoice, open: keepOpen, active: true, state: 'connecting', detail: 'Requesting microphone access', transcript: '', response: '', level: 0, muted: false, error: ''};
          try {
            await client.start();
          } catch (error) {
            if (this.browserVoiceClient === client) this.browserVoiceClient = null;
            this.browserVoice = {...this.browserVoice, active: false, state: 'idle', error: error.message || String(error)};
          }
        },
        handleBrowserVoiceEvent(type, payload = {}) {
          if (type === 'state') {
            const state = String(payload.state || 'idle');
            const working = payload.working_on || {};
            const detail = state === 'working'
              ? ('Using tools' + (working.title ? ' · ' + working.title : ''))
              : ({connecting: 'Connecting to Koder', reconnecting: 'Restoring the connection', listening: 'Listening for you', recording: 'I can hear you', transcribing: 'Turning speech into text', processing: 'Koder is thinking', speaking: 'Koder is speaking', idle: 'Conversation ended'}[state] || '');
            this.browserVoice = {...this.browserVoice, state, detail, error: state === 'listening' ? '' : this.browserVoice.error};
            return;
          }
          if (type === 'ready') {
            this.browserVoice = {...this.browserVoice, active: true, error: ''};
			this.voicePresence = {...this.voicePresence, occupied: true, owned_by_browser: true, device_kind: 'browser'};
			if (this.browserVoice.mode === 'ptt' && this.browserVoice.pttHeld) this.browserVoiceClient?.startPTT();
            return;
          }
          if (type === 'transcript') {
            this.browserVoice = {...this.browserVoice, transcript: String(payload.transcript || '').trim(), response: ''};
            return;
          }
          if (type === 'message') {
            const message = payload.message || {};
            this.browserVoice = {...this.browserVoice, response: String(message.spoken_text || '').trim()};
            return;
          }
          if (type === 'render') {
            this.browserVoice = {...this.browserVoice, detail: 'Showing the result in the conversation'};
            return;
          }
          if (type === 'muted') {
            this.browserVoice = {...this.browserVoice, muted: !!payload.muted};
            return;
          }
		  if (type === 'mode') {
			this.browserVoice = {...this.browserVoice, mode: payload.mode === 'vad' ? 'vad' : 'ptt'};
			return;
		  }
          if (type === 'error') {
            this.browserVoice = {...this.browserVoice, error: String(payload.error || 'Voice conversation failed'), detail: ''};
          }
        },
        async stopBrowserVoice() {
          const client = this.browserVoiceClient;
          this.browserVoiceClient = null;
          if (client) await client.stop();
		  this.browserVoice = {...this.browserVoice, active: false, state: 'idle', level: 0, muted: false, detail: ''};
		  await this.refreshVoiceChatPresence();
        },
        async closeBrowserVoice() {
          this.browserVoice = {...this.browserVoice, open: false};
        },
        toggleBrowserVoice() {
          if (this.browserVoice.active) return this.stopBrowserVoice();
          return this.startBrowserVoice();
        },
		async setBrowserVoiceMode(mode) {
		  const next = mode === 'vad' ? 'vad' : 'ptt';
		  writePreference('browserVoiceMode', next);
		  this.browserVoice = {...this.browserVoice, mode: next, pttHeld: false};
		  this.browserVoiceClient?.setMode(next);
		  if (next === 'vad' && !this.browserVoice.active) await this.startBrowserVoice();
		},
		async beginBrowserVoicePTT(event) {
		  if (event?.button !== undefined && event.button !== 0) return;
		  if (this.voiceOccupiedByOther()) return this.showToast(this.voicePresenceLabel());
		  this.browserVoice = {...this.browserVoice, mode: 'ptt', pttHeld: true};
		  writePreference('browserVoiceMode', 'ptt');
		  if (!this.browserVoice.active) await this.startBrowserVoice();
		  if (this.browserVoice.pttHeld) this.browserVoiceClient?.startPTT();
		},
		endBrowserVoicePTT() {
		  this.browserVoice = {...this.browserVoice, pttHeld: false};
		  this.browserVoiceClient?.stopPTT();
		},
        toggleBrowserVoiceMute() {
          if (this.browserVoiceClient) this.browserVoiceClient.setMuted(!this.browserVoice.muted);
        },
        finishBrowserVoiceUtterance() {
          if (this.browserVoiceClient) this.browserVoiceClient.finishUtterance();
        },
        browserVoiceCircleClass() {
          return 'voice-' + String(this.browserVoice.state || 'idle') + (this.browserVoice.muted ? ' voice-muted' : '');
        },
        browserVoiceStatusLabel() {
          return ({connecting: 'Connecting', reconnecting: 'Reconnecting', listening: 'Listening', recording: 'You are speaking', transcribing: 'Understanding', processing: 'Thinking', working: 'Working', speaking: 'Speaking', idle: 'Voice conversation'}[this.browserVoice.state] || 'Voice conversation');
        },
        applyTTSSettings(settings) {
          if (!settings) return;
          this.ttsSettings = Object.assign({}, this.ttsSettings || {}, settings);
          if (this.settings?.ui) this.settings.ui.tts = Object.assign({}, this.settings.ui.tts || {}, this.ttsSettings);
        },
        playTTSAudioResult(result) {
            const audioBase64 = result.audio_base64 || result.AudioBase64 || '';
            if (!audioBase64) return;
            if (this.ttsAudio) {
              this.ttsAudio.pause();
              this.ttsAudio = null;
            }
            const contentType = result.content_type || result.ContentType || 'application/octet-stream';
            const audio = new Audio('data:' + contentType + ';base64,' + audioBase64);
            this.ttsAudio = audio;
            audio.play().catch(err => this.showToast(err.message || 'TTS playback failed'));
        },
        testTTSOutput() {
          const text = String(this.ttsTestText || '').trim();
          if (!text || this.ttsTestBusy) return;
          this.ttsTestBusy = true;
          const tts = Object.assign({}, this.settings?.ui?.tts || {});
          this.rpc('tts_speech', {text, tts}).then(result => {
            this.playTTSAudioResult(result);
            this.showToast('TTS test played');
          }).catch(err => {
            this.showToast(err.message || 'TTS test failed');
          }).finally(() => {
            this.ttsTestBusy = false;
          });
        },
        activeAccessSettings() { return this.state.access?.settings || this.state.Access?.Settings || {}; },
        accessPresets() { return this.state.access?.presets || this.state.Access?.Presets || []; },
        globalAccessMounts() { return this.state.access?.global_mounts || this.state.Access?.GlobalMounts || []; },
        accessSummary(settings) {
          settings = settings || {};
          return (settings.network ? 'net on' : 'net off') + ', project ' + (settings.project || 'readwrite');
        },
        cloneAccessSettings(settings) {
          const src = settings || {};
          return {
            network: !!src.network,
            project: src.project || 'readwrite',
            home: src.home || 'none',
            root: src.root || 'readonly',
            tmp: src.tmp || 'session',
            mounts: Array.isArray(src.mounts) ? src.mounts.map(m => ({path: m.path || '', mode: m.mode || 'readonly'})) : [],
          };
        },
        openAccessDialog() {
          this.accessDraft = this.cloneAccessSettings(this.activeAccessSettings());
          this.showAccess = true;
          this.showModels = false; this.showSettings = false; this.closeMobileSidebar(); this.reportClientStateSoon();
        },
        closeAccessDialog() { this.showAccess = false; this.reportClientStateSoon(); },
        applyAccessPreset(settings) { this.accessDraft = this.cloneAccessSettings(settings); },
        addAccessMount(settings) {
          if (!settings) return;
          if (!Array.isArray(settings.mounts)) settings.mounts = [];
          settings.mounts.push({path: '', mode: 'readonly'});
        },
        deleteAccessMount(settings, index) {
          if (!settings?.mounts) return;
          settings.mounts.splice(index, 1);
        },
        addGlobalAccessMount() {
          if (!this.settings?.access) return;
          if (!Array.isArray(this.settings.access.global_mounts)) this.settings.access.global_mounts = [];
          this.settings.access.global_mounts.push({path: '', mode: 'readonly'});
        },
        deleteGlobalAccessMount(index) {
          if (!this.settings?.access?.global_mounts) return;
          this.settings.access.global_mounts.splice(index, 1);
        },
        saveAccessSettings() {
          this.rpc('set_access_settings', this.accessDraft).then(result => {
            if (result?.access) {
              this.state.access = result.access;
              this.state.Access = result.access;
            }
            this.closeAccessDialog();
          }).catch(err => this.showToast(err.message));
        },
        openModelDialog() {
          this.modelPickerTarget = null;
          this.showModels = true; this.modelQuery = ''; this.modelSettingsStatus = ''; this.modelSettingsStatusKind = 'secondary';
          this.closeMobileSidebar();
          this.reportClientStateSoon();
          this.$nextTick(() => this.$refs.modelSearch?.focus());
          this.refreshModelOptions();
          this.loadActiveModelSettings();
        },
        openSettingsModelPicker(target) {
          this.modelPickerTarget = Object.assign({kind: ''}, target || {});
          this.showModels = true; this.modelQuery = ''; this.modelSettingsDraft = null; this.modelSettingsStatus = ''; this.modelSettingsStatusKind = 'secondary';
          this.reportClientStateSoon();
          this.$nextTick(() => this.$refs.modelSearch?.focus());
          this.refreshModelOptions();
        },
        refreshModelOptions() {
          this.modelLoading = true; this.modelOptions = [];
          this.rpc('list_models', {})
            .then(result => {
              this.modelOptions = (result.models || []).slice().sort((a, b) => Number(!!b.default) - Number(!!a.default));
            })
            .catch(err => { this.showToast(err.message); })
            .finally(() => { this.modelLoading = false; });
        },
        closeModelDialog() { this.showModels = false; this.modelPickerTarget = null; this.modelSettingsDraft = null; this.modelSettingsStatus = ''; this.reportClientStateSoon(); },
        filteredModels() {
          const q = this.modelQuery.trim().toLowerCase();
          const models = this.modelPickerModels();
          if (!q) return models;
          return models.filter(m => [m.provider_id, m.provider_label, m.model_id, m.source_provider_id, m.source_model_id, m.owned_by].filter(Boolean).join(' ').toLowerCase().includes(q));
        },
        selectModel(model) {
          if (this.modelPickerTarget) {
            this.applyModelPickerSelection(model);
            this.closeModelDialog();
            return;
          }
          if (model && model.supports_chat === false) {
            this.showToast('This model supports TTS output, not chat completions.');
            return;
          }
          this.rpc('set_model', {provider_id: model.provider_id, model_id: model.model_id}).then(result => {
            this.noteChatModelSet(result, model);
            this.loadModelSettings(model.provider_id, model.model_id);
          }).catch(err => this.showToast(err.message));
        },
        modelPickerTitle() {
          if (!this.modelPickerTarget) return 'Select model';
          return this.modelPickerTarget.title || 'Select model';
        },
        modelPickerSubtitle() {
          if (!this.modelPickerTarget) return this.activeModelLabel();
          return this.modelPickerTarget.subtitle || 'Settings';
        },
        modelPickerCurrentValue() {
          const target = this.modelPickerTarget;
          if (!target) return JSON.stringify([this.activeProvider() || '', this.activeModel() || '']);
          if (target.kind === 'default') return this.defaultModelValue();
          if (target.kind === 'tts') return this.ttsModelValue();
          if (target.kind === 'decision') return this.decisionModelValue();
          if (target.kind === 'compaction') return this.compactionModelValue();
          if (target.kind === 'thinking') return this.thinkingModelValue();
          return '';
        },
        modelPickerModels() {
          const models = this.modelOptions || [];
          const target = this.modelPickerTarget;
		  if (target?.kind === 'custom') return models.filter(model => model.detected && !model.custom);
          if (target?.kind === 'tts') {
            const current = this.modelPickerCurrentValue();
            return models.filter(model => model.supports_tts || this.modelOptionValue(model) === current);
          }
          if (target?.kind === 'decision') {
            // Browser tasks can decide with a decision model or a chat model.
            const current = this.modelPickerCurrentValue();
            return models.filter(model => model.supports_decisions || model.supports_chat !== false || this.modelOptionValue(model) === current);
          }
          if (!target || target.chatOnly) return models.filter(model => model.supports_chat !== false);
          return models;
        },
        modelPickerModelCurrent(model) {
          if (!model) return false;
          return this.modelOptionValue(model) === this.modelPickerCurrentValue();
        },
        applyModelPickerSelection(model) {
          if (!model || !this.modelPickerTarget) return;
          const value = this.modelOptionValue(model);
		  if (this.modelPickerTarget.kind === 'custom') { this.createCustomModelFromDetected(model); return; }
          if (this.modelPickerTarget.kind === 'default') this.setDefaultModelValue(value);
          if (this.modelPickerTarget.kind === 'tts') this.setTTSModelValue(value);
          if (this.modelPickerTarget.kind === 'decision') this.setDecisionModelValue(value);
          if (this.modelPickerTarget.kind === 'compaction') this.setCompactionModelValue(value);
          if (this.modelPickerTarget.kind === 'thinking') this.setThinkingModelValue(value);
        },
        blankableNumber(value) {
          if (value === null || value === undefined || value === '') return null;
          const number = Number(value);
          return Number.isFinite(number) ? number : null;
        },
        normalizeModelSettingsDraft(raw = {}) {
          const draft = Object.assign({
            original_provider_id: raw.provider_id || '',
            original_model_id: raw.model_id || '',
            provider_id: raw.provider_id || '',
            model_id: raw.model_id || '',
            source_provider_id: raw.source_provider_id || raw.provider_id || '',
            source_model_id: raw.source_model_id || raw.model_id || '',
            custom: !!raw.custom,
            editable: !!raw.editable,
            backing_detected: !!raw.backing_detected,
            context_window: raw.context_window || 32768,
            model_preset: raw.model_preset || 'auto',
            model_options: raw.model_options && typeof raw.model_options === 'object' ? Object.assign({}, raw.model_options) : {},
            temperature: raw.temperature ?? null,
            top_p: raw.top_p ?? null,
            min_p: raw.min_p ?? null,
            top_k: raw.top_k || 0,
            repeat_penalty: raw.repeat_penalty ?? null,
            thinking_mode: raw.thinking_mode || 'auto',
            thinking_budget: raw.thinking_budget || 0,
            reasoning_effort: raw.reasoning_effort || '',
            extra_body: raw.extra_body || {},
            extra_body_text: this.formatModelExtraBodyText(raw.extra_body),
          }, raw || {});
          draft.model_options = draft.model_options && typeof draft.model_options === 'object' ? Object.assign({}, draft.model_options) : {};
          return this.refreshModelOverlayDraft(draft);
        },
        modelOverlayTemplates(draft = null) {
          const catalog = this.settings?.model_overlays || draft?.model_overlays || {};
          return Array.isArray(catalog.templates) ? catalog.templates : [];
        },
        modelOverlayChoices(draft = null) {
          return [
            {id: 'auto', title: 'Auto-detect'},
            {id: 'default', title: 'Generic only'},
            ...this.modelOverlayTemplates(draft).filter(item => item?.id && item.id !== 'generic').map(item => ({id: item.id, title: item.title || item.id})),
          ];
        },
        modelOverlayGlobMatches(pattern, value) {
          const escaped = String(pattern || '').replace(/[.+^${}()|[\]\\]/g, '\\$&').replace(/\*/g, '.*').replace(/\?/g, '.');
          try { return new RegExp('^' + escaped + '$', 'i').test(String(value || '')); } catch (_) { return false; }
        },
        resolveModelOverlayDraft(draft) {
          if (!draft) return {ids: [], title: 'Generic model options', controls: []};
          const templates = this.modelOverlayTemplates(draft);
          if (!templates.length && draft.resolved_overlay) return draft.resolved_overlay;
          const selection = String(draft.model_preset || 'auto').trim().toLowerCase() || 'auto';
          const modelID = String(draft.source_model_id || draft.model_id || '').trim();
          const matched = templates.filter(item => {
            if (item?.id === 'generic') return true;
            if (selection === 'default') return false;
            if (selection !== 'auto') return item?.id === selection;
            const patterns = Array.isArray(item?.match?.model_ids) ? item.match.model_ids : [];
            return patterns.some(pattern => this.modelOverlayGlobMatches(pattern, modelID));
          }).sort((a, b) => Number(a?.priority || 0) - Number(b?.priority || 0) || String(a?.id || '').localeCompare(String(b?.id || '')));
          const controls = [];
          const indexes = new Map();
          let title = 'Generic model options';
          for (const item of matched) {
            if (item?.id !== 'generic' && item?.title) title = item.title;
            for (const control of (item?.controls || [])) {
              if (indexes.has(control.id)) controls[indexes.get(control.id)] = control;
              else { indexes.set(control.id, controls.length); controls.push(control); }
            }
          }
          return {ids: matched.map(item => item.id), title, controls};
        },
        refreshModelOverlayDraft(draft) {
          if (!draft) return draft;
          const overlay = this.resolveModelOverlayDraft(draft);
          const current = draft.model_options && typeof draft.model_options === 'object' ? draft.model_options : {};
          const next = {};
          for (const control of (overlay.controls || [])) {
            if (Object.prototype.hasOwnProperty.call(current, control.id)) next[control.id] = current[control.id];
            else if (Object.prototype.hasOwnProperty.call(control, 'default')) next[control.id] = control.default;
          }
          draft.resolved_overlay = overlay;
          draft.model_options = next;
          return draft;
        },
        modelOverlayControls(draft) {
          return (draft?.resolved_overlay?.controls || []).filter(control => control?.type !== 'hidden');
        },
        normalizedModelOverlayOptions(draft) {
          const values = draft?.model_options || {};
          const out = {};
          for (const control of (draft?.resolved_overlay?.controls || [])) {
            let value = values[control.id];
            if (value === '' || value === null || value === undefined) continue;
            if (control.type === 'number') {
              value = Number(value);
              if (!Number.isFinite(value)) continue;
            }
            if (control.type === 'checkbox') value = !!value;
            out[control.id] = value;
          }
          return out;
        },
        modelSettingsEditable() {
          return !!(this.modelSettingsDraft && (this.modelSettingsDraft.editable || this.modelSettingsDraft.custom));
        },
        modelSettingsPersistedCustom() {
          return !!(this.modelSettingsDraft && this.modelSettingsDraft.custom && this.modelSettingsDraft.original_provider_id && this.modelSettingsDraft.original_model_id);
        },
        modelSettingsIsDefault() {
          const draft = this.modelSettingsDraft;
          if (!draft) return false;
          return (this.modelOptions || []).some(item => item.provider_id === draft.provider_id && item.model_id === draft.model_id && item.default);
        },
        uniqueCustomModelID(providerID, sourceModelID) {
          const base = String(sourceModelID || 'model').trim() + ' custom';
          const used = new Set([...(this.modelOptions || []), ...(this.settings?.models || []), ...(this.modelConfigRows() || [])]
            .filter(item => item.provider_id === providerID)
            .map(item => String(item.model_id || '').trim())
            .filter(Boolean));
          if (!used.has(base)) return base;
          for (let idx = 2; idx < 1000; idx++) {
            const next = base + ' ' + idx;
            if (!used.has(next)) return next;
          }
          return base + ' ' + Date.now();
        },
        duplicateModelDraft(source, providerID = '', sourceModelID = '') {
          const raw = JSON.parse(JSON.stringify(source || {}));
          const nextProviderID = String(providerID || raw.provider_id || raw.source_provider_id || '').trim();
          const nextSourceProviderID = String(raw.source_provider_id || nextProviderID).trim();
          const nextSourceModelID = String(sourceModelID || raw.source_model_id || raw.model_id || '').trim();
          return this.normalizeModelSettingsDraft(Object.assign({}, raw, {
            original_provider_id: '',
            original_model_id: '',
            provider_id: nextProviderID,
            model_id: this.uniqueCustomModelID(nextProviderID, nextSourceModelID),
            source_provider_id: nextSourceProviderID,
            source_model_id: nextSourceModelID,
            custom: true,
            editable: true,
          }));
        },
        customizeModelSettings() {
          if (!this.modelSettingsDraft) return;
          const sourceProviderID = String(this.modelSettingsDraft.source_provider_id || this.modelSettingsDraft.provider_id || '').trim();
          const sourceModelID = String(this.modelSettingsDraft.source_model_id || this.modelSettingsDraft.model_id || '').trim();
          this.modelSettingsDraft = this.duplicateModelDraft(this.modelSettingsDraft, sourceProviderID, sourceModelID);
          this.modelSettingsStatus = 'Customize this model globally under a new name, then save.'; this.modelSettingsStatusKind = 'secondary';
        },
        duplicateActiveModelSettings() {
          if (!this.modelSettingsDraft) return;
          this.modelSettingsDraft = this.duplicateModelDraft(this.modelSettingsDraft);
          this.modelSettingsStatus = 'Duplicated model settings under a new global name. Save to keep it.'; this.modelSettingsStatusKind = 'secondary';
        },
        activeModelSettingsKey() {
          const info = this.activeModelInfo();
          return {provider_id: info.provider_id || this.activeProvider(), model_id: info.model_id || this.activeModel()};
        },
        loadActiveModelSettings() {
          const key = this.activeModelSettingsKey();
          if (!key.provider_id || !key.model_id) return;
          this.loadModelSettings(key.provider_id, key.model_id);
        },
        loadModelSettings(providerID, modelID) {
          providerID = String(providerID || '').trim(); modelID = String(modelID || '').trim();
          if (!providerID || !modelID) return;
          this.rpc('model_config', {provider_id: providerID, model_id: modelID})
            .then(result => { this.modelSettingsDraft = this.normalizeModelSettingsDraft(result); })
            .catch(err => { this.modelSettingsStatus = err.message; this.modelSettingsStatusKind = 'danger'; });
        },
        saveActiveModelSettings() {
          if (!this.modelSettingsDraft) return;
          const payload = Object.assign({}, this.modelSettingsDraft, {
            context_window: Number(this.modelSettingsDraft.context_window || 0),
            temperature: this.blankableNumber(this.modelSettingsDraft.temperature),
            top_p: this.blankableNumber(this.modelSettingsDraft.top_p),
            min_p: this.blankableNumber(this.modelSettingsDraft.min_p),
            top_k: Number(this.modelSettingsDraft.top_k || 0),
            repeat_penalty: this.blankableNumber(this.modelSettingsDraft.repeat_penalty),
            thinking_budget: Number(this.modelSettingsDraft.thinking_budget || 0),
            model_options: this.normalizedModelOverlayOptions(this.modelSettingsDraft),
          });
          delete payload.model_overlays;
          delete payload.resolved_overlay;
          delete payload.extra_body_text;
          this.modelSettingsSaving = true; this.modelSettingsStatus = ''; this.modelSettingsStatusKind = 'secondary';
          this.rpc('save_model_config', payload).then(result => {
            this.modelSettingsDraft = this.normalizeModelSettingsDraft(result);
            this.modelSettingsStatus = 'Saved global model settings'; this.modelSettingsStatusKind = 'success';
            return this.rpc('set_model', {provider_id: result.provider_id, model_id: result.model_id}).then(() => this.refreshModelOptions());
          }).catch(err => { this.modelSettingsStatus = err.message; this.modelSettingsStatusKind = 'danger'; }).finally(() => { this.modelSettingsSaving = false; });
        },
        setActiveModelAsDefault() {
          const draft = this.modelSettingsDraft;
          if (!draft?.provider_id || !draft?.model_id) return;
          this.modelSettingsSaving = true; this.modelSettingsStatus = ''; this.modelSettingsStatusKind = 'secondary';
          this.rpc('set_default_model', {provider_id: draft.provider_id, model_id: draft.model_id}).then(result => {
            this.setSettingsState(result);
            this.modelOptions = (this.modelOptions || []).map(item => Object.assign({}, item, {default: item.provider_id === draft.provider_id && item.model_id === draft.model_id}));
            this.modelSettingsStatus = 'Set as default model'; this.modelSettingsStatusKind = 'success';
          }).catch(err => { this.modelSettingsStatus = err.message; this.modelSettingsStatusKind = 'danger'; }).finally(() => { this.modelSettingsSaving = false; });
        },
        async deleteActiveModelConfig() {
          const draft = this.modelSettingsDraft;
          if (!draft?.provider_id || !draft?.model_id || !this.modelSettingsPersistedCustom()) return;
          if (!await this.requestConfirmation({title: 'Delete custom model?', message: 'Delete custom model “' + draft.model_id + '”?', confirmLabel: 'Delete', danger: true})) return;
          this.modelSettingsSaving = true; this.modelSettingsStatus = ''; this.modelSettingsStatusKind = 'secondary';
          this.rpc('delete_model_config', {provider_id: draft.provider_id, model_id: draft.model_id}).then(result => {
            this.setSettingsState(result);
            this.modelSettingsDraft = null;
            this.modelSettingsStatus = 'Deleted custom model'; this.modelSettingsStatusKind = 'success';
            return this.refreshModelOptions();
          }).catch(err => { this.modelSettingsStatus = err.message; this.modelSettingsStatusKind = 'danger'; }).finally(() => { this.modelSettingsSaving = false; });
        },
        // The picker lists only what the server returns for this opening, as
        // the settings and model dialogs do, so every browser shows the same
        // sessions however long its page has been open.
        openSessionDialog() {
          this.showSessions = true; this.closeSessionEditor();
          this.sessionState = this.normalizeSessionState({project_root: this.sessionState.project_root});
          this.reportClientStateSoon();
          this.refreshSessionSelector();
        },
        closeSessionDialog() { this.showSessions = false; this.closeSessionEditor(); this.sessionLoadSeq++; this.sessionLoading = false; this.reportClientStateSoon(); },
        refreshSessionSelector() {
          const seq = ++this.sessionLoadSeq;
          this.sessionLoading = true; this.sessionLoadError = '';
          return this.rpc('list_sessions', {}).then(result => {
            if (seq !== this.sessionLoadSeq) return;
            this.sessionState = this.normalizeSessionState(result);
            this.applyScheduledJobs(result?.scheduled_jobs);
            this.applyRunningProcesses(result?.running_processes);
            this.state.sessions = this.sessionState.sessions;
            this.state.Sessions = this.state.sessions;
            this.state.quick_chats = this.sessionState.quick_chats;
            this.state.QuickChats = this.state.quick_chats;
            this.state.project_root = this.sessionState.project_root || this.state.project_root || '';
            this.state.ProjectRoot = this.state.project_root;
            if (this.sessionSearchQuery.trim()) this.scheduleSessionSearch(true);
          }).catch(err => {
            if (seq === this.sessionLoadSeq) this.sessionLoadError = err.message;
          }).finally(() => { if (seq === this.sessionLoadSeq) this.sessionLoading = false; });
        },
        loadWelcomeSessions() { return this.refreshSessionSelector(); },
        applyScheduledJobs(counts) {
          if (!counts || typeof counts !== 'object') return;
          this.scheduledJobs = {sessions: counts.sessions || {}, chats: counts.chats || {}};
        },
        // How many cron jobs a session or chat has, so the lists can show which will run on their own.
        sessionScheduledCount(session) { return Number(this.scheduledJobs.sessions[this.sessionID(session)] || 0); },
        chatScheduledCount(chat) { return Number(this.scheduledJobs.chats[this.chatID(chat)] || 0); },
        applyRunningProcesses(counts) {
          if (!counts || typeof counts !== 'object') return;
          this.runningProcesses = {sessions: counts.sessions || {}, chats: counts.chats || {}};
        },
        // How many commands still run in a session or chat.
        sessionRunningCount(session) { return Number(this.runningProcesses.sessions[this.sessionID(session)] || 0); },
        chatRunningCount(chat) { return Number(this.runningProcesses.chats[this.chatID(chat)] || 0); },
        runningCountTitle(count, what) { return count === 1 ? 'A command is running in this ' + what : count + ' commands are running in this ' + what; },
        scheduledCountTitle(count, what) { return count === 1 ? 'This ' + what + ' has a scheduled prompt' : 'This ' + what + ' has ' + count + ' scheduled prompts'; },
        normalizeSessionState(value) {
          const source = value || {};
          const sessions = source.sessions || source.Sessions || [];
          const quickChats = source.quick_chats || source.QuickChats || [];
          return {
            project_root: source.project_root || source.ProjectRoot || '',
            sessions: Array.isArray(sessions) ? sessions : [],
            quick_chats: Array.isArray(quickChats) ? quickChats : [],
          };
        },
        sessionRows() {
          if (!this.sessionTypeFilters.sessions) return [];
          return this.filterManagedSessions(this.allSessionRows().filter(session => !this.isVoiceSession(session)));
        },
        voiceSessionRows() {
          if (!this.sessionTypeFilters.voice) return [];
          return this.filterManagedSessions(this.allSessionRows().filter(session => this.isVoiceSession(session)));
        },
        // sessionPickerRows lists every visible session, quick chat and voice
        // chat together, most recently used first.
        sessionPickerRows() {
          return [...this.sessionRows(), ...this.quickChatRows(), ...this.voiceSessionRows()]
            .sort((a, b) => this.sessionLastUsed(b) - this.sessionLastUsed(a));
        },
        sessionLastUsed(session) { return Date.parse(session?.UpdatedAt || session?.updated_at || '') || 0; },
        visibleSessionCount() { return this.sessionPickerRows().length; },
        filterManagedSessions(rows) {
          return rows.filter(session => this.sessionMatchesStatus(session) && this.sessionMatchesSearch(session));
        },
        sessionMatchesStatus(session) {
          if (this.sessionArchived(session)) return !!this.sessionStatusFilters.archived;
          if (this.sessionFavorite(session) && this.sessionStatusFilters.starred) return true;
          return !!this.sessionStatusFilters.active;
        },
        sessionMatchesSearch(session) {
          return !Array.isArray(this.sessionSearchIDs) || this.sessionSearchIDs.includes(this.sessionID(session));
        },
        toggleSessionTypeFilter(filter) {
          this.sessionTypeFilters = {...this.sessionTypeFilters, [filter]: !this.sessionTypeFilters[filter]};
        },
        toggleSessionStatusFilter(filter) {
          this.sessionStatusFilters = {...this.sessionStatusFilters, [filter]: !this.sessionStatusFilters[filter]};
        },
        sessionTypeCount(filter) {
          if (filter === 'chats') return this.filterManagedSessions(this.allQuickChatRows()).length;
          const rows = this.allSessionRows().filter(session => filter === 'voice' ? this.isVoiceSession(session) : !this.isVoiceSession(session));
          return this.filterManagedSessions(rows).length;
        },
        sessionFilterCount(filter) {
          const rows = [...this.allSessionRows(), ...this.allQuickChatRows()].filter(session => this.sessionMatchesType(session) && this.sessionMatchesSearch(session));
          if (filter === 'archived') return rows.filter(session => this.sessionArchived(session)).length;
          if (filter === 'starred') return rows.filter(session => this.sessionFavorite(session) && !this.sessionArchived(session)).length;
          return rows.filter(session => !this.sessionArchived(session)).length;
        },
        sessionMatchesType(session) {
          if (this.isQuickSession(session)) return !!this.sessionTypeFilters.chats;
          if (this.isVoiceSession(session)) return !!this.sessionTypeFilters.voice;
          return !!this.sessionTypeFilters.sessions;
        },
        scheduleSessionSearch(immediate = false) {
          if (this.sessionSearchTimer) clearTimeout(this.sessionSearchTimer);
          const query = this.sessionSearchQuery.trim();
          const seq = ++this.sessionSearchSeq;
          if (!query) {
            this.sessionSearchIDs = null;
            this.sessionSearching = false;
            this.sessionSearchTimer = null;
            return;
          }
          const run = () => {
            this.sessionSearchTimer = null;
            this.sessionSearching = true;
            this.rpc('search_sessions', {query}).then(result => {
              if (seq !== this.sessionSearchSeq) return;
              this.sessionSearchIDs = Array.isArray(result?.session_ids) ? result.session_ids : [];
            }).catch(err => {
              if (seq === this.sessionSearchSeq) this.showToast(err.message);
            }).finally(() => {
              if (seq === this.sessionSearchSeq) this.sessionSearching = false;
            });
          };
          if (immediate) run(); else this.sessionSearchTimer = setTimeout(run, 300);
        },
        allSessionRows() {
          if (this.showSessions && Array.isArray(this.sessionState.sessions)) return this.sessionState.sessions;
          return this.normalizeSessionState(this.state).sessions || this.sessionState.sessions || [];
        },
        allQuickChatRows() {
          if (this.showSessions && Array.isArray(this.sessionState.quick_chats)) return this.sessionState.quick_chats;
          return this.normalizeSessionState(this.state).quick_chats || this.sessionState.quick_chats || [];
        },
        quickChatRows() {
          if (!this.sessionTypeFilters.chats) return [];
          return this.filterManagedSessions(this.allQuickChatRows());
        },
        activeSessionID() { return this.currentSessionID(); },
        currentSession() { return this.state.session || this.state.Session || {}; },
        sessionID(session) { return session.ID || session.id; },
        sessionTitle(session) { return session.Title || session.title || 'New Session'; },
        sessionArchived(session) { return !!(session?.Archived || session?.archived); },
        sessionFavorite(session) { return !!(session?.Favorite || session?.favorite); },
        isQuickSession(session) { return String(session?.kind || session?.Kind || '').toLowerCase() === 'quick'; },
        isVoiceSession(session) { return String(session?.kind || session?.Kind || '').toLowerCase() === 'voice'; },
        workspaceTitleSuffix() {
          const root = String(this.state.project_root || this.state.ProjectRoot || '').trim();
          return root ? `(${root})` : '';
        },
        sessionProjectRoot(session) { return session.ProjectRoot || session.project_root || ''; },
        beginHydratingSession(id) {
          id = String(id || '').trim();
          if (!id) return;
          const session = [...this.allSessionRows(), ...this.allQuickChatRows()].find(row => this.sessionID(row) === id) || {};
          this.hydratingSession = {active: true, id, title: this.sessionTitle(session), error: ''};
          this.showSessions = false;
          this.closeSessionEditor();
          this.state.session = null;
          this.state.Session = null;
          this.state.snapshot = {};
          this.state.Snapshot = {};
          this.state.active_chat_id = '';
          this.state.ActiveChatID = '';
          this.syncBrowserTabActivity();
          history.pushState(null, '', this.sessionURL(id));
          this.reportClientStateSoon();
        },
        switchSession(id, ev) {
          if (!id) return;
          if (this.shouldOpenInNewTab(ev)) {
            this.openURLInNewTab(this.sessionURL(id));
            return;
          }
          if (id === this.activeSessionID()) { this.closeSessionDialog(); return; }
          this.beginHydratingSession(id);
          this.allowSessionURLSync = true;
          this.rpc('switch_session', {session_id: id}).then(s => { this.applyState(s); this.closeSessionDialog(); }).catch(err => {
            const message = err.message || 'session hydration failed';
            this.hydratingSession = {...this.hydratingSession, active: false, error: message};
            this.showToast(message);
          });
        },
        newQuickChat(ev) {
          if (this.quickChatCreating) return;
          const newTab = this.shouldOpenInNewTab(ev);
          let pendingTab = null;
          if (newTab) {
            pendingTab = window.open('', '_blank');
            if (!pendingTab) { this.showToast('The browser blocked the new Quick Chat tab.'); return; }
            try {
              pendingTab.opener = null;
              pendingTab.document.title = 'Creating Quick Chat';
              pendingTab.document.body.innerHTML = '<p style="font:16px system-ui;padding:2rem">Creating Quick Chat…</p>';
            } catch (_) {}
          }
          this.quickChatCreating = true;
          this.rpc('new_quick_chat', {}).then(result => {
            const sessionID = String(result?.session_id || '').trim();
            const chatID = String(result?.chat_id || '').trim();
            if (!sessionID || !chatID) throw new Error('Quick Chat creation returned no session');
            const url = this.chatURL(chatID, sessionID);
            if (pendingTab) { pendingTab.location.replace(url); return; }
            this.beginHydratingSession(sessionID);
            this.allowSessionURLSync = true;
            return this.rpc('switch_session', {session_id: sessionID}).then(state => { this.applyState(state, {scrollToBottom: true}); this.closeSessionDialog(); });
          }).catch(err => {
            if (pendingTab && !pendingTab.closed) pendingTab.close();
            this.showToast(err.message || 'Quick Chat creation failed');
          }).finally(() => { this.quickChatCreating = false; });
        },
        async closeQuickChat(id) {
          id = String(id || '').trim();
          if (!id || !await this.requestConfirmation({title: 'Close Quick Chat?', message: 'Permanently delete this Quick Chat, its chat history, and generated files?', confirmLabel: 'Close and delete', danger: true})) return;
          const close = cancelActive => this.rpc('close_quick_chat', {session_id: id, cancel_active: cancelActive});
          close(false).then(state => { this.applyState(state); return this.refreshSessionSelector(); }).catch(async err => {
            if (!String(err.message || '').includes('cancellation confirmation')) { this.showToast(err.message); return; }
            if (!await this.requestConfirmation({title: 'Cancel active work?', message: 'This Quick Chat is active. Cancel its current work and close it now?', confirmLabel: 'Cancel and close', danger: true})) return;
            close(true).then(state => { this.applyState(state); return this.refreshSessionSelector(); }).catch(closeErr => this.showToast(closeErr.message));
          });
        },
        beginPromoteQuickChat(session) {
          this.quickPromotion = {sessionID: this.sessionID(session), mode: 'move_to_new_folder', projectRoot: '', discardGeneratedFiles: false, busy: false, error: ''};
          this.showQuickPromotion = true;
        },
        closeQuickPromotion() {
          if (this.quickPromotion.busy) return;
          this.showQuickPromotion = false;
        },
        browsePromotionFolder() {
          this.openFolderPicker('promotion', this.quickPromotion.projectRoot);
        },
        promoteQuickChat() {
          const draft = this.quickPromotion;
          if (!draft.sessionID || draft.busy) return;
          draft.busy = true; draft.error = '';
          this.rpc('promote_quick_chat', {
            session_id: draft.sessionID, mode: draft.mode, project_root: String(draft.projectRoot || '').trim(), discard_generated_files: !!draft.discardGeneratedFiles,
          }).then(state => {
            this.applyState(state); this.showQuickPromotion = false;
            return this.rpc('list_sessions', {});
          }).then(result => { if (result) this.sessionState = this.normalizeSessionState(result); }).catch(err => { draft.error = err.message; }).finally(() => { draft.busy = false; });
        },
        beginCreateSessionFromWelcome() {
          this.sessionState = this.normalizeSessionState(this.state);
          this.beginCreateSession();
        },
        beginCreateSession() {
          this.sessionEditorMode = 'create';
          this.sessionDraft = {id: '', title: '', projectRoot: this.state.project_root || '', createProjectRoot: false, missingProjectRoot: '', error: ''};
          this.showSessionEditor = true;
        },
        beginEditSession(session) {
          this.sessionEditorMode = 'edit';
          this.sessionDraft = {id: this.sessionID(session), title: this.sessionTitle(session), projectRoot: this.sessionProjectRoot(session), createProjectRoot: false, missingProjectRoot: '', error: ''};
          this.showSessionEditor = true;
        },
        closeSessionEditor() {
          this.showSessionEditor = false;
          this.sessionDraft = {id: '', title: '', projectRoot: '', createProjectRoot: false, missingProjectRoot: '', error: ''};
        },
        browseProjectFolder() {
          this.openFolderPicker('session', this.sessionDraft.projectRoot);
        },
        openFolderPicker(target, path) {
          this.folderPicker = {open: true, target, path: String(path || '').trim(), parent: '', folders: [], loading: false, error: ''};
          this.loadFolderPicker(this.folderPicker.path);
        },
        closeFolderPicker() {
          this.folderPicker.open = false;
        },
        loadFolderPicker(path) {
          if (this.folderPicker.loading) return;
          this.folderPicker.loading = true;
          this.folderPicker.error = '';
          this.rpc('browse_project_folder', {path: String(path || '').trim()}).then(result => {
            this.folderPicker.path = String(result?.path || '');
            this.folderPicker.parent = String(result?.parent || '');
            this.folderPicker.folders = Array.isArray(result?.folders) ? result.folders : [];
          }).catch(err => {
            this.folderPicker.error = err.message || 'Unable to browse this folder';
          }).finally(() => { this.folderPicker.loading = false; });
        },
        openFolderPickerChild(name) {
          const base = String(this.folderPicker.path || '').replace(/[\\/]$/, '');
          const separator = base.includes('\\') && !base.includes('/') ? '\\' : '/';
          this.loadFolderPicker(base + separator + name);
        },
        chooseFolderPickerPath() {
          const path = String(this.folderPicker.path || '').trim();
          if (!path) return;
          if (this.folderPicker.target === 'promotion') {
            this.quickPromotion.projectRoot = path;
          } else {
            this.sessionDraft.projectRoot = path;
            this.sessionDraft.createProjectRoot = false;
            this.sessionDraft.missingProjectRoot = '';
            this.sessionDraft.error = '';
          }
          this.closeFolderPicker();
        },
        saveSessionEditor() {
          let title = String(this.sessionDraft.title || '').trim();
          if (this.sessionEditorMode === 'edit') {
            if (!title) title = 'New Session';
            const id = this.sessionDraft.id;
            if (!id) return;
            this.rpc('rename_session', {session_id: id, title}).then(s => {
              this.applyState(s);
              return this.rpc('list_sessions', {});
            }).then(result => {
              this.sessionState = this.normalizeSessionState(result || this.sessionState);
              this.closeSessionEditor();
            });
            return;
          }
          const projectRoot = String(this.sessionDraft.projectRoot || '').trim();
          if (projectRoot !== this.sessionDraft.missingProjectRoot) {
            this.sessionDraft.createProjectRoot = false;
            this.sessionDraft.missingProjectRoot = '';
            this.sessionDraft.error = '';
          }
          this.allowSessionURLSync = true;
          this.rpc('new_session', {title, project_root: projectRoot, create_project_root: !!this.sessionDraft.createProjectRoot}).then(s => {
            this.applyState(s);
            this.closeSessionDialog();
          }).catch(err => {
            const message = err.message || 'create session failed';
            if (message.includes('project root does not exist:')) {
              this.sessionDraft.missingProjectRoot = projectRoot;
              this.sessionDraft.createProjectRoot = false;
              this.sessionDraft.error = message;
              return;
            }
            this.showToast(message);
          });
        },
        async deleteSession(id) {
          if (!id) return;
          if (!await this.requestConfirmation({title: 'Delete session?', message: 'Delete this session and all of its chats and history? This cannot be undone.', confirmLabel: 'Delete', danger: true})) return;
          this.rpc('delete_session', {session_id: id}).then(s => {
            this.applyState(s);
            return this.refreshSessionSelector();
          }).catch(err => this.showToast(err.message));
        },
        updateSessionOrganization(session, changes) {
          const id = this.sessionID(session);
          if (!id) return;
          this.rpc('update_session', Object.assign({session_id: id}, changes)).then(s => {
            this.applyState(s);
            return this.rpc('list_sessions', {});
          }).then(result => { this.sessionState = this.normalizeSessionState(result || this.sessionState); })
            .catch(err => this.showToast(err.message));
        },
        toggleSessionFavorite(session) {
          this.updateSessionOrganization(session, {favorite: !this.sessionFavorite(session)});
        },
        async archiveSession(session) {
          if (!await this.requestConfirmation({title: 'Archive session?', message: 'This session will move out of the active list.', confirmLabel: 'Archive'})) return;
          this.updateSessionOrganization(session, {archived: true});
        },
        restoreSession(session) {
          this.updateSessionOrganization(session, {archived: false});
        },
        openProviderDialog() { this.openSettingsDialog('providers'); },
        providerRows() { return this.providerState.providers || []; },
		normalizeRuntimeHealth(health) {
		  const state = health && typeof health === 'object' ? health : {};
		  return Object.assign({status: 'unknown', detail: 'Runtime health has not been observed yet.', checked_at: '', latency_ms: 0, model_count: 0}, state);
		},
        providerHealthState(id) {
		  const provider = this.providerRows().find(item => item.id === String(id || ''));
		  return this.normalizeRuntimeHealth(provider?.health);
		},
		modelHealthState(model) {
		  return this.normalizeRuntimeHealth(model?.health);
		},
		runtimeHealthBadge(state) {
		  state = this.normalizeRuntimeHealth(state);
		  return {healthy: 'healthy', unhealthy: 'unhealthy', disabled: 'disabled'}[state.status] || 'unknown';
		},
		runtimeHealthClass(state) {
		  state = this.normalizeRuntimeHealth(state);
		  return {healthy: 'text-success', unhealthy: 'text-danger', disabled: 'text-secondary'}[state.status] || 'text-secondary';
		},
		runtimeHealthBadgeClass(state) {
		  state = this.normalizeRuntimeHealth(state);
		  return {healthy: 'text-bg-success', unhealthy: 'text-bg-danger', disabled: 'text-bg-secondary'}[state.status] || 'text-bg-secondary';
		},
		runtimeHealthIcon(state) {
		  state = this.normalizeRuntimeHealth(state);
		  return {healthy: 'bi-check-circle-fill', unhealthy: 'bi-exclamation-triangle-fill', disabled: 'bi-pause-circle'}[state.status] || 'bi-question-circle';
		},
		runtimeHealthTitle(state) {
		  state = this.normalizeRuntimeHealth(state);
		  const checked = state.checked_at ? new Date(state.checked_at).toLocaleString() : '';
		  const operation = String(state.operation || '').replaceAll('_', ' ');
		  return (state.detail || 'No runtime health detail.') + (operation ? '\nOperation ' + operation : '') + (checked ? '\nObserved ' + checked : '') + (state.latency_ms ? '\nLatency ' + state.latency_ms + ' ms' : '');
        },
        providerHealthBadge(id) {
		  return this.runtimeHealthBadge(this.providerHealthState(id));
        },
        providerHealthTitle(id) {
		  return this.runtimeHealthTitle(this.providerHealthState(id));
        },
		providerHealthSummary(id) {
		  const state = this.providerHealthState(id);
		  if (state.status === 'healthy') {
			const count = Number(state.model_count || 0);
			const operation = String(state.operation || '').replaceAll('_', ' ');
			return 'Healthy' + (count ? ' · ' + count + ' model' + (count === 1 ? '' : 's') : '') + (operation ? ' · ' + operation : '') + (state.latency_ms ? ' · ' + state.latency_ms + ' ms' : '');
		  }
		  if (state.status === 'unhealthy') return 'Unhealthy · ' + (state.detail || 'Provider request failed');
		  if (state.status === 'disabled') return 'Disabled';
		  return 'Health unknown';
		},
		providerHealthClass(id) {
		  return this.runtimeHealthClass(this.providerHealthState(id));
		},
		providerHealthIcon(id) {
		  return this.runtimeHealthIcon(this.providerHealthState(id));
		},
		providerOfferingBadges(id) {
		  const models = [...(this.settings?.models || []), ...(this.modelOptions || [])].filter(model => (model.source_provider_id || model.provider_id) === id);
		  return Array.from(new Set(models.flatMap(model => this.modelCapabilityBadges(model))));
		},
		modelHealthBadge(model) { return this.runtimeHealthBadge(this.modelHealthState(model)); },
		modelHealthTitle(model) { return this.runtimeHealthTitle(this.modelHealthState(model)); },
		modelHealthClass(model) { return this.runtimeHealthClass(this.modelHealthState(model)); },
		modelHealthIcon(model) { return this.runtimeHealthIcon(this.modelHealthState(model)); },
		modelHealthSummary(model) {
		  const state = this.modelHealthState(model);
		  const operation = String(state.operation || '').replaceAll('_', ' ');
		  if (state.status === 'healthy') return 'Healthy' + (operation ? ' · ' + operation : '') + (state.latency_ms ? ' · ' + state.latency_ms + ' ms' : '');
		  if (state.status === 'unhealthy') return 'Unhealthy · ' + (state.detail || 'Model unavailable');
		  if (state.status === 'disabled') return 'Disabled';
		  return 'Health unknown';
		},
        setProviderDraft(draft) {
          this.providerDraft = Object.assign({headers: {}}, draft || {});
          this.providerModelOptions = [];
          this.providerProbe = null;
          this.providerNameEdited = false;
          this.providerStatus = ''; this.providerStatusKind = 'secondary';
        },
        // An existing provider is already probed; a new one is once Test succeeds.
        providerDetected() { return !!this.providerProbe || !!this.providerDraft?.original_provider_id && !!(this.providerState.drafts || {})[this.providerDraft.original_provider_id]; },
        editProvider(id) {
          const draft = (this.providerState.drafts || {})[id];
          if (!draft) return;
          this.setProviderDraft(draft);
          this.showProviderEditor = true;
        },
        addProvider() {
          this.rpc('new_provider_draft', {}).then(draft => {
            this.setProviderDraft(draft);
            this.showProviderEditor = true;
          }).catch(err => this.showToast(err.message));
        },
        // reprobeProvider probes a saved provider's server again and keeps what it finds.
        reprobeProvider(id) {
          if (!id || this.providerReprobing[id]) return;
          this.providerReprobing = Object.assign({}, this.providerReprobing, {[id]: true});
          this.rpc('reprobe_provider', {provider_id: id}).then(result => {
            this.applyProviderMutation(result);
            const probe = result?.probe || {};
            if (probe.auth_required) { this.showToast(id + ': the server wants an API key'); return; }
            this.showToast(id + ': ' + (probe.model_count || 0) + ' model' + (probe.model_count === 1 ? '' : 's') + (probe.features?.length ? ' · ' + probe.features.join(', ') : ''));
          }).catch(err => this.showToast(id + ': ' + err.message)).finally(() => {
            const next = Object.assign({}, this.providerReprobing); delete next[id]; this.providerReprobing = next;
          });
        },
        closeProviderEditor() { this.showProviderEditor = false; this.providerDraft = null; this.providerProbe = null; this.providerModelOptions = []; this.providerStatus = ''; this.providerStatusKind = 'secondary'; },
        providerDraftPayload() {
          if (!this.providerDraft) return null;
          return Object.assign({}, this.providerDraft, {headers: this.providerDraft.headers || {}});
        },
        testProvider() {
          const payload = this.providerDraftPayload(); if (!payload) return;
          this.providerTesting = true; this.providerStatus = ''; this.providerStatusKind = 'secondary';
          this.providerProbe = null;
          this.rpc('test_provider', payload).then(result => {
            if (result.auth_required) {
              this.providerStatus = (payload.api_key ? 'The server rejected this API key. ' : 'This server needs an API key. ') + (result.error || '');
              this.providerStatusKind = 'warning';
              return;
            }
            this.providerProbe = result;
            if (this.providerDraft) {
              if (result.base_url) this.providerDraft.base_url = result.base_url;
              if (result.suggested_id) this.providerDraft.provider_id = result.suggested_id;
              // A new provider is named after its address until the user names it.
              if (result.suggested_name && !this.providerNameEdited) this.providerDraft.name = result.suggested_name;
            }
            const count = result.model_count || 0;
            const sample = (result.models || []).slice(0, 4).join(', ');
            this.providerModelOptions = result.models || [];
            if (result.selected_model && this.providerDraft) {
              this.providerDraft.model = result.selected_model;
              this.addOrUpdateModelConfig(this.providerDraft.provider_id, result.selected_model);
            }
            if (this.providerDraft) {
              this.providerDraft.prompt_progress_probed = !!result.prompt_progress_probed;
              this.providerDraft.prompt_progress_supported = !!result.prompt_progress_supported;
			  this.providerDraft.prompt_progress_checked_at = result.prompt_progress_checked_at || '';
            }
            const selected = result.selected_model ? ' Selected ' + result.selected_model + '.' : '';
            const progress = result.prompt_progress_probed ? (' Prompt progress ' + (result.prompt_progress_supported ? 'supported.' : 'not supported.')) : '';
            this.providerStatus = 'Connected: ' + count + ' model' + (count === 1 ? '' : 's') + (sample ? ' (' + sample + ')' : '') + '.' + selected + progress;
            this.providerStatusKind = 'success';
          }).catch(err => { this.providerStatus = err.message; this.providerStatusKind = 'danger'; }).finally(() => { this.providerTesting = false; });
        },
        saveProvider() {
          const payload = this.providerDraftPayload(); if (!payload) return;
          this.providerSaving = true; this.providerStatus = ''; this.providerStatusKind = 'secondary';
          this.rpc('save_provider', payload).then(result => {
			this.applyProviderMutation(result);
            this.providerStatus = 'Saved provider'; this.providerStatusKind = 'success';
            this.showProviderEditor = false;
          }).catch(err => { this.providerStatus = err.message; this.providerStatusKind = 'danger'; }).finally(() => { this.providerSaving = false; });
        },
        async deleteProvider(id) {
          if (!id || !await this.requestConfirmation({title: 'Delete provider?', message: 'Delete this provider and its model settings?', confirmLabel: 'Delete', danger: true})) return;
          this.rpc('delete_provider', {provider_id: id}).then(result => {
			this.applyProviderMutation(result);
			this.showToast('Provider deleted');
          }).catch(err => this.showToast(err.message));
        },
		applyProviderMutation(result) {
			this.providerState = result?.providers || result || this.providerState;
			const preferences = result?.preferences || {};
			const patch = {providers: this.providerState};
			for (const key of ['models', 'model_configs']) {
				if (preferences[key] !== undefined) patch[key] = preferences[key];
			}
			this.commitImmediateSettings(patch, {
				default_provider: this.providerState.default_provider || '',
				default_model: this.providerState.default_model || ''
			});
			if (result?.state) this.applyState(result.state);
		},
		setProviderEnabled(item, enabled, input) {
			if (!item?.id) return;
			if (input) input.disabled = true;
			this.rpc('set_provider_enabled', {provider_id: item.id, enabled}).then(result => {
				this.applyProviderMutation(result);
				this.showToast((item.name || item.id) + (enabled ? ' enabled' : ' disabled'));
			}).catch(err => {
				if (input) input.checked = !item.disabled;
				this.showToast(err.message);
			}).finally(() => { if (input) input.disabled = false; });
		},
        openSettingsDialog(tab = 'overview') {
          this.showSettings = true; this.settingsTab = this.normalizeSettingsTab(tab); this.settingsLoading = true; this.settingsStatus = ''; this.settingsStatusKind = 'secondary';
          this.reportClientStateSoon();
          this.rpc('preferences_state', {}).then(state => {
            this.setSettingsState(state);
			if (this.settingsTab === 'voice') this.loadVoiceDevices();
			if (this.settingsTab === 'memory') this.loadMemories();
          }).finally(() => { this.settingsLoading = false; });
        },
        async closeSettingsDialog() {
          if (this.settingsDirty() && !await this.requestConfirmation({title: 'Discard changes?', message: 'Discard unsaved settings changes?', confirmLabel: 'Discard', danger: true})) return;
		  this.showSettings = false; this.settings = null; this.settingsBaselineJSON = ''; this.settingsStatus = '';
		  this.closeBrowserEditor(); this.closeCodexEditor(); this.closeClaudeEditor(); this.closeProviderEditor(); this.closeModelDetails(); this.closeModelConfigEditor(); this.closeMCPEditor(); this.closeSkillInspector(); this.reportClientStateSoon();
        },
        setSettingsState(state) {
          this.settings = state || {};
		  this.settingsHealth = this.settings.health || this.settingsHealth;
		  delete this.settings.health;
          if (!this.settings.ui) this.settings.ui = {};
		  if (!this.settings.ui.tts) this.settings.ui.tts = {enabled: false, provider_id: '', model_id: '', voice: 'alloy', response_format: 'wav', speed: 1, pcm_sample_rate: 24000};
		  if (!this.settings.browser) this.settings.browser = {engines: true, chrome: {enabled: true, executable: '', headed: true}, user_chrome: {enabled: false, attach: 'auto'}, obscura: {enabled: true, executable: '', stealth: false}, enabled: true, executable: '', attach: '', headed: true, operation_timeout_seconds: 30, max_tabs_per_chat: 8, max_tabs_global: 32, task_engine: 'obscura', task_decision_provider_id: '', task_decision_model_id: '', task_max_steps: 8};
		  if (!this.settings.codex) this.settings.codex = {configured: true, enabled: true, executable: 'codex', home: ''};
		  if (!this.settings.claude) this.settings.claude = {configured: true, enabled: true, executable: 'claude', config_dir: ''};
		  if (!this.settings.access) this.settings.access = {settings: this.cloneAccessSettings({}), presets: [], global_mounts: []};
		  if (!Array.isArray(this.settings.access.global_mounts)) this.settings.access.global_mounts = [];
		  if (!this.settings.skills) this.settings.skills = {items: [], roots: [], disabled_paths: [], catalog_max_chars: 12000};
		  if (!Array.isArray(this.settings.skills.items)) this.settings.skills.items = [];
		  if (!Array.isArray(this.settings.skills.roots)) this.settings.skills.roots = [];
		  if (!Array.isArray(this.settings.skills.disabled_paths)) this.settings.skills.disabled_paths = [];
		  if (!this.settings.tool_permissions) this.settings.tool_permissions = {policy: null, mcp_functions: []};
		  if (!this.settings.tool_permissions.policy) this.settings.tool_permissions.policy = {default: 'allow', ask_read_only_mcp: false, rules: []};
		  if (!Array.isArray(this.settings.tool_permissions.policy.rules)) this.settings.tool_permissions.policy.rules = [];
		  if (!Array.isArray(this.settings.tool_permissions.mcp_functions)) this.settings.tool_permissions.mcp_functions = [];
		  this.browserStatus = this.settings.browser_runtime || this.browserStatus;
		  delete this.settings.browser_runtime;
          this.applyTTSSettings(this.settings.ui.tts);
          this.providerState = this.settings.providers || this.providerState;
          if (this.settingsTab === 'models') this.ensureDetectedDefaultModel();
          this.settingsBaselineJSON = this.settingsSnapshotJSON();
        },
		commitImmediateSettings(patch, generalPatch = null) {
			if (!this.settings) return;
			const clone = value => JSON.parse(JSON.stringify(value));
			for (const [key, value] of Object.entries(patch || {})) this.settings[key] = clone(value);
			if (generalPatch) Object.assign(this.settings.general || (this.settings.general = {}), generalPatch);
			if (!this.settingsBaselineJSON) return;
			try {
				const baseline = JSON.parse(this.settingsBaselineJSON);
				for (const [key, value] of Object.entries(patch || {})) baseline[key] = clone(value);
				if (generalPatch) Object.assign(baseline.general || (baseline.general = {}), generalPatch);
				this.settingsBaselineJSON = JSON.stringify(baseline);
			} catch (_) {}
		},
        settingsSnapshotJSON() {
          try { return JSON.stringify(this.settings || {}); } catch (_) { return ''; }
        },
        settingsDirty() {
          return !!(this.settings && this.settingsBaselineJSON && this.settingsSnapshotJSON() !== this.settingsBaselineJSON);
        },
        discardSettingsChanges() {
		  this.closeBrowserEditor(); this.closeCodexEditor(); this.closeClaudeEditor(); this.closeProviderEditor(); this.closeModelConfigEditor(); this.closeMCPEditor(); this.closeSkillInspector();
          this.settingsLoading = true; this.settingsStatus = ''; this.settingsStatusKind = 'secondary';
          this.rpc('preferences_state', {}).then(state => {
            this.setSettingsState(state);
            if (this.settingsTab === 'models') this.ensureDetectedDefaultModel();
            this.settingsStatus = 'Discarded unsaved changes'; this.settingsStatusKind = 'secondary';
          }).catch(err => {
            this.settingsStatus = err.message; this.settingsStatusKind = 'danger';
          }).finally(() => { this.settingsLoading = false; });
        },
		normalizeSettingsTab(tab) {
		  return {general: 'overview', providers: 'integrations', codex: 'backends', claude: 'backends', browser: 'tools', mcp: 'integrations', security: 'voice', tts: 'voice', compaction: 'conversation', thinking: 'conversation'}[tab] || tab || 'overview';
		},
		settingsTabs() { return ['overview', 'models', 'integrations', 'backends', 'tools', 'search', 'skills', 'memory', 'voice', 'conversation', 'access', 'permissions', 'prompts']; },
		// The tool permission editor. Rules are a tree read from the most
		// specific level down; the server applies them, these only describe.
		toolPermissionActions() { return [{value: 'allow', label: 'Run'}, {value: 'ask', label: 'Ask first'}, {value: 'deny', label: 'Refuse'}]; },
		addToolPermissionRule() {
		  this.settings?.tool_permissions?.policy?.rules?.push({tool: 'mcp', pattern: '*', action: 'ask'});
		},
		deleteToolPermissionRule(idx) {
		  this.settings?.tool_permissions?.policy?.rules?.splice(idx, 1);
		},
		toolPermissionToolLabel(tool) {
		  if (tool === '*') return 'Any tool';
		  if (tool === 'mcp') return 'MCP functions';
		  const item = (this.settings?.tool_defaults || []).find(item => item.tool === tool) || this.toolPermissionActionTool(tool);
		  return item?.label || tool;
		},
		// toolPermissionActionTool is a native tool with actions, such as
		// browser, whose rules can name one action.
		toolPermissionActionTool(tool) {
		  return (this.settings?.tool_permissions?.action_tools || []).find(item => item.tool === tool) || null;
		},
		toolPermissionPatternList(rule) {
		  if (rule?.tool === 'mcp') return 'tool-permission-mcp-targets';
		  return this.toolPermissionActionTool(rule?.tool) ? 'tool-permission-actions-' + rule.tool : null;
		},
		// toolPermissionToolOptions lists MCP, the native tools, and "any
		// tool", keeping a rule's own tool even if it is not registered.
		toolPermissionToolOptions(rule) {
		  const native = (this.settings?.tool_defaults || [])
			.filter(item => item.tool && item.tool !== 'mcp')
			.map(item => ({value: item.tool, label: item.label || item.tool}))
			.sort((a, b) => a.label.localeCompare(b.label));
		  for (const item of this.settings?.tool_permissions?.action_tools || []) {
			if (!native.some(option => option.value === item.tool)) native.push({value: item.tool, label: item.label || item.tool});
		  }
		  native.sort((a, b) => a.label.localeCompare(b.label));
		  const options = [{value: 'mcp', label: 'MCP functions'}, ...native, {value: '*', label: 'Any tool'}];
		  if (rule?.tool && !options.some(option => option.value === rule.tool)) options.push({value: rule.tool, label: rule.tool});
		  return options;
		},
		toolPermissionMCPTargets() {
		  const targets = [];
		  for (const fn of this.settings?.tool_permissions?.mcp_functions || []) {
			const server = fn.server + '/*';
			if (!targets.includes(server)) targets.push(server);
			targets.push(fn.server + '/' + fn.name);
		  }
		  return targets;
		},
		toolPermissionPatternPlaceholder(rule) {
		  if (rule?.tool === 'mcp') return 'server/function, server/*, or *';
		  if (rule?.tool === 'bash' || rule?.tool === 'exec_command') return 'Command, such as git push*';
		  const actionTool = this.toolPermissionActionTool(rule?.tool);
		  if (actionTool) return 'Action, such as ' + (actionTool.actions.includes('evaluate') ? 'evaluate' : actionTool.actions[0]) + ', or *';
		  return '* for every call';
		},
		// toolPermissionRuleSummary says in words what a rule does.
		toolPermissionRuleSummary(rule) {
		  const verb = {allow: 'Runs', ask: 'Asks before running', deny: 'Refuses'}[rule?.action] || 'Applies to';
		  const pattern = String(rule?.pattern || '').trim();
		  const every = !pattern || pattern === '*';
		  const wildcard = /(^|[^\\])[*?]/.test(pattern);
		  let subject;
		  if (rule?.tool === '*') {
			subject = every ? 'every tool call' : 'tool calls matching ' + pattern;
		  } else if (rule?.tool === 'mcp') {
			const server = pattern.endsWith('/*') ? pattern.slice(0, -2) : '';
			if (every) subject = 'every MCP function';
			else if (server && !/[*?]/.test(server)) subject = 'every function of the ' + server + ' MCP server';
			else if (wildcard) subject = 'MCP functions matching ' + pattern;
			else subject = 'the MCP function ' + pattern;
		  } else if (this.toolPermissionActionTool(rule?.tool) && !every) {
			const label = this.toolPermissionToolLabel(rule?.tool);
			subject = wildcard ? label + ' actions matching ' + pattern : 'the ' + label + ' action ' + pattern;
		  } else {
			const label = this.toolPermissionToolLabel(rule?.tool);
			subject = every ? 'every ' + label + ' call' : label + ' calls matching ' + pattern;
		  }
		  let text = verb + ' ' + subject + '.';
		  if (rule?.tool === 'mcp' && rule?.action === 'ask' && (every || wildcard) && !this.settings?.tool_permissions?.policy?.ask_read_only_mcp) {
			text += ' Functions their server marks read-only run without asking.';
		  }
		  return text;
		},
		searchProviders() { return this.settings?.search?.providers || []; },
		moveSearchProvider(index, delta) {
		  const list = this.searchProviders();
		  const target = index + delta;
		  if (target < 0 || target >= list.length) return;
		  const [item] = list.splice(index, 1);
		  list.splice(target, 0, item);
		},
		// startSearchDrag follows the pointer on window: moving the row in
		// the DOM would drop a pointer capture on the grip.
		startSearchDrag(ev, id) {
		  if (ev.button > 0) return;
		  ev.preventDefault();
		  this.searchDragID = id;
		  const move = e => this.moveSearchDrag(e);
		  const end = () => {
			window.removeEventListener('pointermove', move);
			window.removeEventListener('pointerup', end);
			window.removeEventListener('pointercancel', end);
			this.searchDragID = '';
		  };
		  window.addEventListener('pointermove', move);
		  window.addEventListener('pointerup', end);
		  window.addEventListener('pointercancel', end);
		},
		// moveSearchDrag moves the dragged provider to the row under the
		// pointer, scrolling the settings pane near its edges.
		moveSearchDrag(ev) {
		  if (!this.searchDragID) return;
		  const pane = document.querySelector('.settings-form');
		  if (pane) {
			const box = pane.getBoundingClientRect();
			if (ev.clientY < box.top + 40) pane.scrollBy(0, -12);
			else if (ev.clientY > box.bottom - 40) pane.scrollBy(0, 12);
		  }
		  const target = document.elementFromPoint(ev.clientX, ev.clientY)?.closest('[data-search-provider]')?.dataset.searchProvider;
		  if (!target || target === this.searchDragID) return;
		  const list = this.searchProviders();
		  const from = list.findIndex(p => p.id === this.searchDragID);
		  const to = list.findIndex(p => p.id === target);
		  if (from < 0 || to < 0) return;
		  list.splice(to, 0, list.splice(from, 1)[0]);
		},
		searchProviderMissing(item) {
		  if (item.needs_key && !item.api_key_set && !String(item.api_key || '').trim() && !String(item.api_key_env || '').trim()) return 'Needs an API key';
		  if (item.needs_key && item.clear_api_key && !String(item.api_key || '').trim() && !String(item.api_key_env || '').trim()) return 'Needs an API key';
		  if (item.needs_base_url && !String(item.base_url || '').trim()) return 'Needs a base URL';
		  return '';
		},
		searchProviderStatus(item) {
		  const test = this.searchTests[item.id];
		  if (test?.busy) return {cls: 'text-secondary', icon: 'bi-hourglass-split', text: 'Testing…'};
		  if (test?.error) return {cls: 'text-danger', icon: 'bi-exclamation-triangle-fill', text: test.error};
		  if (test?.result) return {cls: 'text-success', icon: 'bi-check-circle-fill', text: test.result.results + ' results in ' + test.result.elapsed_ms + ' ms'};
		  const missing = this.searchProviderMissing(item);
		  if (missing) return {cls: item.enabled ? 'text-danger' : 'text-secondary', icon: item.enabled ? 'bi-exclamation-triangle-fill' : 'bi-key', text: missing};
		  return item.enabled ? {cls: 'text-success', icon: 'bi-check-circle-fill', text: 'Enabled'} : {cls: 'text-secondary', icon: 'bi-pause-circle', text: 'Disabled'};
		},
		testSearchProvider(item) {
		  this.searchTests = Object.assign({}, this.searchTests, {[item.id]: {busy: true}});
		  this.rpc('test_search_provider', item).then(result => {
			this.searchTests = Object.assign({}, this.searchTests, {[item.id]: {result}});
		  }).catch(err => {
			this.searchTests = Object.assign({}, this.searchTests, {[item.id]: {error: err.message || 'test failed'}});
		  });
		},
        selectSettingsTab(tab) {
		  tab = this.normalizeSettingsTab(tab);
          this.settingsTab = tab;
          if (tab === 'models') this.ensureDetectedDefaultModel();
		  if (tab === 'voice') this.loadVoiceDevices();
		  if (tab === 'memory') this.loadMemories();
        },
		loadMemories() {
		  this.rpc('memories', {session_id: this.currentSessionID()}).then(state => { this.memoryState = state; }).catch(err => { this.memoryStatus = err.message; });
		},
		memoryItems(scope) { return (this.memoryState && this.memoryState[scope]) || []; },
		newMemory(scope) {
		  this.memoryStatus = '';
		  this.memoryEditor = {scope, name: '', description: '', content: '', create: true};
		},
		editMemory(item) {
		  this.memoryStatus = '';
		  this.memoryEditor = {scope: item.scope, name: item.name, description: item.description, content: item.content, create: false};
		},
		saveMemoryEditor() {
		  const editor = this.memoryEditor;
		  if (!editor) return;
		  this.rpc('save_memory', Object.assign({session_id: this.currentSessionID()}, editor)).then(state => {
			this.memoryState = state;
			this.memoryEditor = null;
			this.memoryStatus = '';
		  }).catch(err => { this.memoryStatus = err.message; });
		},
		async deleteMemoryEditor() {
		  const editor = this.memoryEditor;
		  if (!editor || editor.create) return;
		  if (!await this.requestConfirmation({title: 'Delete memory?', message: 'Delete the ' + editor.scope + ' memory "' + editor.name + '"?', confirmLabel: 'Delete', danger: true})) return;
		  this.rpc('delete_memory', {session_id: this.currentSessionID(), scope: editor.scope, name: editor.name}).then(state => {
			this.memoryState = state;
			this.memoryEditor = null;
		  }).catch(err => { this.memoryStatus = err.message; });
		},
        settingsTabLabel(tab) {
		  return {overview: 'Overview', models: 'Models', integrations: 'Integrations', backends: 'Backends', tools: 'Tools', search: 'Search', skills: 'Skills', memory: 'Memory', voice: 'Voice & devices', conversation: 'Conversation', access: 'Access', permissions: 'Permissions', prompts: 'Prompts'}[tab] || tab;
        },
		settingsTabIcon(tab) {
		  return {overview: 'bi-grid', models: 'bi-cpu', integrations: 'bi-plug', backends: 'bi-terminal', tools: 'bi-tools', search: 'bi-search', skills: 'bi-stars', memory: 'bi-journal-text', voice: 'bi-mic', conversation: 'bi-chat-square-text', access: 'bi-shield-lock', permissions: 'bi-shield-check', prompts: 'bi-braces-asterisk'}[tab] || 'bi-gear';
		},
        settingsTabDescription(tab) {
          return {
			overview: 'Readiness, appearance, and common destinations',
			models: 'Detected models, custom variants, and defaults',
			integrations: 'External model providers and MCP servers',
			backends: 'Engines that execute chat turns',
			tools: 'Built-in tools and browsers',
			search: 'Providers for the web_search tool, tried in this order',
			skills: 'Portable project, shared, and built-in workflows',
			memory: 'Notes the model keeps across chats',
			voice: 'Speech output and registered Android devices',
			conversation: this.settings?.compaction?.current_selection_text || 'Turn limits, context management, and reasoning',
            access: 'Default sandbox access for new sessions',
			permissions: 'Which tool calls run, ask you first, or are refused',
			prompts: 'Advanced system prompt overrides',
          }[tab] || '';
        },
		settingsIssues() { return Array.isArray(this.settingsHealth?.issues) ? this.settingsHealth.issues : []; },
		settingsIssueCount() { return Number(this.settingsHealth?.issue_count ?? this.settingsIssues().length) || 0; },
		settingsNeedsSetup() { return !!this.settingsHealth?.needs_setup; },
		settingsIssueSummary() {
		  const count = this.settingsIssueCount();
		  return count === 1 ? '1 setting needs attention' : count + ' settings need attention';
		},
		settingsButtonClass() {
		  if (this.settingsNeedsSetup()) return 'btn-warning settings-setup-pulse';
		  if (this.settingsIssueCount()) return 'btn-outline-warning';
		  return 'btn-outline-secondary';
		},
		settingsButtonTitle() {
		  if (this.settingsNeedsSetup()) return 'Set up Koder: a model provider is required';
		  if (this.settingsIssueCount()) return this.settingsIssueSummary();
		  return 'Settings';
		},
		settingsSuggestedTab() { return this.settingsNeedsSetup() ? 'integrations' : 'overview'; },
		settingsTabIssueCount(tab) {
		  const target = this.normalizeSettingsTab(tab);
		  if (target === 'overview') return this.settingsIssueCount();
		  return this.settingsIssues().filter(issue => this.normalizeSettingsTab(issue.area) === target).length;
		},
		settingsTargetIssueCount(target) { return this.settingsIssues().filter(issue => String(issue.target || '') === target).length; },
		settingsIssueIcon(issue) {
		  if (issue?.severity === 'setup') return 'bi-plus-circle text-primary';
		  if (issue?.severity === 'warning') return 'bi-exclamation-circle text-warning';
		  return 'bi-x-circle text-danger';
		},
		openSettingsIssue(issue) { this.selectSettingsTab(issue?.area || 'overview'); },
		settingsModelOverview() {
		  const models = this.settings ? this.settingsListRows('models').length : 0;
		  return models + ' model' + (models === 1 ? '' : 's');
		},
		settingsIntegrationOverview() {
		  const providers = Array.isArray(this.settings?.providers?.providers) ? this.settings.providers.providers.length : 0;
		  const mcp = Array.isArray(this.settings?.mcp_servers) ? this.settings.mcp_servers.length : 0;
		  return providers + ' provider' + (providers === 1 ? '' : 's') + ' · ' + mcp + ' MCP server' + (mcp === 1 ? '' : 's');
		},
		openBrowserEditor() {
		  this.showBrowserEditor = true; this.reportClientStateSoon();
		  // The extension connects on its own once installed, so keep its
		  // state current while the dialog is open.
		  this.loadBrowserExtension();
		  clearInterval(this.browserExtensionTimer);
		  this.browserExtensionTimer = setInterval(() => { if (this.showBrowserEditor && this.showSettings) this.loadBrowserExtension(); else clearInterval(this.browserExtensionTimer); }, 3000);
		},
		closeBrowserEditor() { this.showBrowserEditor = false; clearInterval(this.browserExtensionTimer); this.reportClientStateSoon(); },
		async loadBrowserExtension() {
		  try { this.browserExtension = await this.rpc('browser_extension', {}); } catch (err) { this.browserExtension = {error: String(err?.message || err)}; }
		},
		browserExtensionSummary() {
		  const ext = this.browserExtension;
		  if (!ext) return 'Checking…';
		  if (ext.error) return ext.error;
		  if (ext.info?.connected) {
		    const version = (ext.info.user_agent || '').match(/Chrom(?:e|ium)\/([\d.]+)/)?.[1];
		    return 'Connected' + (version ? ' to Chrome ' + version : '') + '.';
		  }
		  if (ext.info?.last_error) return 'Not connected: ' + ext.info.last_error + '.';
		  return ext.seen ? 'Not connected. Koder waits up to 40 seconds for it when a chat opens a tab.' : 'Not installed yet.';
		},
		async copyBrowserExtensionFolder() {
		  try { await navigator.clipboard.writeText(this.browserExtension?.install_dir || ''); this.showToast('Folder copied'); } catch (_) { this.showToast('Could not copy the folder'); }
		},
		async copyBrowserExtensionToken() {
		  try { await navigator.clipboard.writeText(this.browserExtension?.token || ''); this.showToast('Pairing token copied'); } catch (_) { this.showToast('Could not copy the token'); }
		},
		openCodexEditor() { this.showCodexEditor = true; this.reportClientStateSoon(); },
		closeCodexEditor() { this.showCodexEditor = false; this.reportClientStateSoon(); },
		openClaudeEditor() { this.showClaudeEditor = true; this.reportClientStateSoon(); },
		closeClaudeEditor() { this.showClaudeEditor = false; this.reportClientStateSoon(); },
		openPhoneBinding() {
			this.showPhoneBinding = true;
			this.refreshPhoneBinding();
			this.reportClientStateSoon();
		},
		closePhoneBinding() {
			this.showPhoneBinding = false;
			this.phoneBinding = null;
			this.phoneBindingError = '';
			this.reportClientStateSoon();
		},
		refreshPhoneBinding() {
			this.phoneBindingLoading = true;
			this.phoneBindingError = '';
			this.rpc('voice_device_invite', {origin: window.location.origin}).then(result => {
				this.phoneBinding = result;
			}).catch(error => {
				this.phoneBinding = null;
				this.phoneBindingError = error.message || 'Could not create phone binding codes';
			}).finally(() => { this.phoneBindingLoading = false; });
		},
		phoneBindingExpiryLabel() {
			const raw = this.phoneBinding?.expires_at;
			if (!raw) return '';
			const expires = new Date(raw);
			if (Number.isNaN(expires.getTime())) return 'One-time code';
			return 'One-time code · expires ' + expires.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'});
		},
		loadVoiceDevices() {
			this.voiceDevicesLoading = true;
			this.voiceDevicesError = '';
			this.rpc('voice_device_list', {}).then(result => {
				this.voiceDevices = Array.isArray(result?.devices) ? result.devices : [];
			}).catch(error => {
				this.voiceDevicesError = error.message || 'Could not load Android devices';
			}).finally(() => { this.voiceDevicesLoading = false; });
		},
		voiceDeviceDescription(device) {
			return [device?.manufacturer, device?.model, device?.android_version ? 'Android ' + device.android_version : '', device?.app_version ? 'Koder ' + device.app_version : ''].filter(Boolean).join(' · ');
		},
		voiceDeviceLastSeen(device) {
			const raw = device?.last_seen_at || device?.registered_at;
			if (!raw) return '';
			const date = new Date(raw);
			if (Number.isNaN(date.getTime())) return '';
			return (device?.last_seen_at ? 'Last used ' : 'Registered ') + date.toLocaleString();
		},
		async deleteVoiceDevice(device) {
			if (!device?.id || !await this.requestConfirmation({title: 'Delete Android phone?', message: 'Delete ' + (device.name || 'this Android phone') + '? Its saved credential will no longer connect, and the phone must be bound again.', confirmLabel: 'Delete', danger: true})) return;
			this.rpc('voice_device_delete', {device_id: device.id}).then(result => {
				this.voiceDevices = Array.isArray(result?.devices) ? result.devices : this.voiceDevices;
				this.showToast('Android phone deleted');
			}).catch(error => { this.voiceDevicesError = error.message || 'Could not delete Android phone'; });
		},
		browserStatusBadgeClass(status) {
		  const state = String(status?.state || 'unknown');
		  return state === 'running' ? 'text-bg-success' : state === 'error' ? 'text-bg-danger' : state === 'starting' ? 'text-bg-warning' : 'text-bg-secondary';
		},
		// browserEngineLabels names the browser engines in settings.
		browserEngineLabels() { return {chrome: "Koder's Chrome", user_chrome: 'Your Chrome', obscura: 'Obscura'}; },
		browserAnyEngine() {
		  const b = this.settings?.browser || {};
		  return !!(b.chrome?.enabled || b.user_chrome?.enabled || b.obscura?.enabled);
		},
		// browserEnginesSummary lists the browsers that are on, then any error.
		browserEnginesSummary() {
		  const b = this.settings?.browser || {};
		  const labels = this.browserEngineLabels();
		  const on = ['chrome', 'user_chrome', 'obscura'].filter(engine => b[engine]?.enabled).map(engine => labels[engine]);
		  const error = this.browserStatus?.error;
		  if (!on.length) return 'No browser is on.';
		  return on.join(' · ') + (error ? ' — ' + error : '');
		},
		// setBrowserEnabled turns every browser off, remembering which were
		// on, or turns those back on (Koder's Chrome and Obscura by default).
		setBrowserEnabled(on) {
		  const b = this.settings?.browser;
		  if (!b) return;
		  const engines = ['chrome', 'user_chrome', 'obscura'];
		  if (!on) {
			this.browserEnginesBeforeOff = Object.fromEntries(engines.map(engine => [engine, !!b[engine]?.enabled]));
			engines.forEach(engine => { if (b[engine]) b[engine].enabled = false; });
			return;
		  }
		  const restore = this.browserEnginesBeforeOff && Object.values(this.browserEnginesBeforeOff).some(Boolean) ? this.browserEnginesBeforeOff : {chrome: true, user_chrome: false, obscura: true};
		  engines.forEach(engine => { if (b[engine]) b[engine].enabled = !!restore[engine]; });
		},
		browserStatusDescription(status) {
		  status = status || this.browserStatus || {};
		  const details = [status.executable, status.version, status.owned_tabs ? status.owned_tabs + ' tab(s) owned by this chat' : ''].filter(Boolean);
		  return status.error || details.join(' · ') || 'Chrome/Chromium is auto-detected when needed.';
		},
		browserStatusTitle() { return 'Browser: ' + String(this.browserStatus?.state || 'unknown') + (this.browserStatus?.attached ? ' (your Chrome)' : '') + (this.browserStatus?.owned_tabs ? '\n' + this.browserStatus.owned_tabs + ' owned tab(s)' : ''); },
		// refreshBrowserStatus reads the browser's state and this chat's tabs.
		// A call made while one is running runs again after it, so a change
		// reported mid-request is not lost until the next poll.
		refreshBrowserStatus() {
		  if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return;
		  if (this.browserStatusLoading) { this.browserStatusStale = true; return; }
		  this.browserStatusLoading = true;
		  this.browserStatusStale = false;
		  this.rpc('browser_action', {action: 'status'}).then(status => {
			this.browserStatus = status || this.browserStatus;
			return this.loadBrowserTabs();
		  }).catch(() => {}).finally(() => {
			this.browserStatusLoading = false;
			if (this.browserStatusStale) this.refreshBrowserStatus();
		  });
		},
		browserOwnedTabs() { return (this.browserTabs || []).filter(tab => !!tab?.owned); },
		// loadBrowserTabs fetches this chat's tabs while it owns any, so they show in the activity list.
		loadBrowserTabs() {
		  if (this.browserStatus?.state !== 'running' || !(this.browserStatus?.owned_tabs > 0)) { this.browserTabs = []; return; }
		  if (this.browserTabsLoading || !this.ws || this.ws.readyState !== WebSocket.OPEN) return;
		  this.browserTabsLoading = true;
		  return this.rpc('browser_tabs', {}).then(result => {
			this.browserStatus = result?.status || this.browserStatus;
			this.browserTabs = Array.isArray(result?.tabs) ? result.tabs : [];
		  }).catch(() => {}).finally(() => { this.browserTabsLoading = false; });
		},
		openBrowserPreview(tab) {
		  if (!tab?.id) return;
		  if (this.browserPreview?.timer) clearTimeout(this.browserPreview.timer);
          this.browserPreview?.controller?.abort();
		  const generation = Number(this.browserPreview?.generation || 0) + 1;
		  const rate = Math.max(0, Number(this.browserPreview?.rate ?? readPreference('browserPreviewRate', '2')) || 0);
		  this.browserPreview = {open: true, tab: {...tab}, sessionID: this.currentSessionID(), chatID: this.activeChatID(), controller: null, rate, src: '', loading: false, error: '', lastUpdated: '', timer: null, generation};
		  this.reportClientStateSoon();
		  this.refreshBrowserPreview(true);
		},
		closeBrowserPreview() {
		  if (this.browserPreview?.timer) clearTimeout(this.browserPreview.timer);
          this.browserPreview?.controller?.abort();
		  this.browserPreview = {...this.browserPreview, open: false, src: '', loading: false, timer: null, generation: Number(this.browserPreview?.generation || 0) + 1};
		  this.reportClientStateSoon();
		},
		setBrowserPreviewRate(value) {
		  const rate = [0, 1, 2, 5, 10].includes(Number(value)) ? Number(value) : 2;
		  this.browserPreview.rate = rate;
		  writePreference('browserPreviewRate', String(rate));
		  if (this.browserPreview.timer) clearTimeout(this.browserPreview.timer);
		  this.browserPreview.timer = null;
		  if (this.browserPreview.open && rate > 0 && !this.browserPreview.loading) this.browserPreview.timer = setTimeout(() => this.refreshBrowserPreview(), rate * 1000);
		},
		refreshBrowserPreview(immediate = false) {
		  const preview = this.browserPreview;
		  if (!preview?.open || preview.loading || !preview.tab?.id) return;
		  if (!immediate && Number(preview.rate) <= 0) return;
		  if (preview.timer) clearTimeout(preview.timer);
		  preview.timer = null; preview.loading = true; preview.error = '';
		  const generation = preview.generation;
		  const controller = new AbortController();
          preview.controller = controller;
          const timeout = setTimeout(() => controller.abort(), 4000);
          const query = new URLSearchParams({client_id: 'preview-' + this.clientID, selected_session: preview.sessionID || this.currentSessionID(), selected_chat: preview.chatID || this.activeChatID()});
          fetch('/api/rpc/browser_tab_preview?' + query, {
            method: 'POST', headers: {'Content-Type': 'application/json'}, cache: 'no-store',
            signal: controller.signal, body: JSON.stringify({tab_id: preview.tab.id}),
          }).then(async response => {
            const payload = await response.json();
            if (!response.ok || !payload.ok) throw new Error(payload.error || 'Could not capture this tab');
            return payload.result;
          }).then(result => {
			if (!this.browserPreview.open || this.browserPreview.generation !== generation) return;
			const encoded = String(result?.image_base64 || '');
			if (!encoded) throw new Error('Browser returned an empty screenshot');
			this.browserPreview.src = 'data:' + String(result?.mime || 'image/jpeg') + ';base64,' + encoded;
			this.browserPreview.lastUpdated = new Date().toLocaleTimeString();
		  }).catch(err => {
			if (this.browserPreview.open && this.browserPreview.generation === generation) {
              this.browserPreview.src = '';
              this.browserPreview.lastUpdated = '';
              this.browserPreview.error = err.name === 'AbortError' || /deadline exceeded/.test(err.message || '') ? 'Preview is busy. Try refreshing shortly.' : err.message || String(err);
            }
		  }).finally(() => {
            clearTimeout(timeout);
			if (!this.browserPreview.open || this.browserPreview.generation !== generation) return;
			this.browserPreview.loading = false;
			const rate = Number(this.browserPreview.rate) || 0;
			if (rate > 0) this.browserPreview.timer = setTimeout(() => this.refreshBrowserPreview(), rate * 1000);
		  });
		},
		browserAction(action) {
		  this.settingsStatus = ''; this.settingsStatusKind = 'secondary';
		  this.rpc('browser_action', {action}).then(status => {
			this.browserStatus = status || this.browserStatus;
			this.settingsStatus = 'Browser ' + action + ' complete'; this.settingsStatusKind = 'success';
		  }).catch(err => { this.settingsStatus = err.message; this.settingsStatusKind = 'danger'; this.refreshBrowserStatus(); });
		},
		async resetBrowserProfile() {
		  if (!await this.requestConfirmation({title: 'Reset browser profile?', message: 'Permanently remove the logins, cookies, history, and site data of Koder\'s Chrome?', confirmLabel: 'Reset', danger: true})) return;
		  this.browserAction('reset_profile');
		},
        ttsModelOptions() {
          const models = this.settings?.models || [];
          const current = this.ttsModelValue();
          return models.filter(model => model.supports_tts || this.modelOptionValue(model) === current);
        },
        ttsModelValue() {
          const tts = this.settings?.ui?.tts || {};
          if (!tts.provider_id && !tts.model_id) return '';
          return JSON.stringify([tts.provider_id || '', tts.model_id || '']);
        },
        setTTSModelValue(value) {
          if (!this.settings?.ui) return;
          if (!this.settings.ui.tts) this.settings.ui.tts = {};
          if (!value) {
            this.settings.ui.tts.provider_id = '';
            this.settings.ui.tts.model_id = '';
            return;
          }
          let parts = [];
          try {
            parts = JSON.parse(String(value || '[]'));
          } catch (_) {
            parts = [];
          }
          this.settings.ui.tts.provider_id = parts[0] || '';
          this.settings.ui.tts.model_id = parts[1] || '';
        },
        decisionModelValue() {
          const browser = this.settings?.browser || {};
          if (!browser.task_decision_provider_id && !browser.task_decision_model_id) return '';
          return JSON.stringify([browser.task_decision_provider_id || '', browser.task_decision_model_id || '']);
        },
        setDecisionModelValue(value) {
          if (!this.settings?.browser) return;
          let parts = [];
          try {
            parts = JSON.parse(String(value || '[]'));
          } catch (_) {
            parts = [];
          }
          this.settings.browser.task_decision_provider_id = parts[0] || '';
          this.settings.browser.task_decision_model_id = parts[1] || '';
        },
        compactionModelValue() {
          const c = this.settings?.compaction || {};
          if (c.use_chat_model || (!c.provider_id && !c.model_id)) return 'chat';
          return JSON.stringify([c.provider_id || '', c.model_id || '']);
        },
        modelOptionValue(model) {
          return JSON.stringify([model?.provider_id || '', model?.model_id || '']);
        },
        modelOptionLabel(model) {
          if (!model) return '';
          const suffix = [];
          if (model.custom && model.source_model_id) suffix.push('based on ' + this.modelNameWithProvider(model.source_model_id, model.source_provider_id || model.provider_id));
          if (model.custom && model.backing_detected === false) suffix.push('base model missing');
          const label = this.modelDisplayName(model);
          return suffix.length ? label + ' (' + suffix.join(', ') + ')' : label;
        },
        // Models are chosen by name; the provider is shown only when another
        // provider offers a model with the same name.
        modelDisplayName(model) {
          if (!model) return '';
          return this.modelNameWithProvider(model.model_id, model.provider_id, model.provider_label);
        },
        modelNameWithProvider(modelID, providerID, providerLabel = '') {
          modelID = String(modelID || ''); providerID = String(providerID || '');
          const models = this.settings?.models || this.modelOptions || [];
          const ambiguous = models.some(item => item.model_id === modelID && item.provider_id !== providerID);
          if (!ambiguous) return modelID;
          const label = providerLabel || models.find(item => item.provider_id === providerID)?.provider_label || providerID;
          return modelID + ' · ' + label;
        },
        // baseModelOptions lists the detected models a custom model can be
        // based on; a custom model always uses its base model's provider.
        baseModelOptions() {
          return (this.settings?.models || [])
            .filter(model => model.detected)
            .map(model => ({value: this.modelOptionValue(model), label: this.modelDisplayName(model)}))
            .sort((a, b) => a.label.localeCompare(b.label));
        },
        baseModelValue(draft) {
          if (!draft?.source_model_id) return '';
          return JSON.stringify([draft.source_provider_id || draft.provider_id || '', draft.source_model_id]);
        },
        setBaseModel(draft, value) {
          if (!draft) return;
          let parts = [];
          try { parts = JSON.parse(String(value || '[]')); } catch (_) { parts = []; }
          draft.source_provider_id = parts[0] || '';
          draft.source_model_id = parts[1] || '';
          draft.provider_id = draft.source_provider_id;
          this.refreshModelOverlayDraft(draft);
        },
        modelUsageEntries(providerID, modelID) {
          providerID = String(providerID || '').trim(); modelID = String(modelID || '').trim();
          if (!providerID || !modelID) return [];
          const entries = [];
          const same = (p, m) => String(p || '') === providerID && String(m || '') === modelID;
          if (same(this.settings?.general?.default_provider, this.settings?.general?.default_model)) entries.push({key: 'default', label: 'default', detail: 'Default model for new sessions'});
          if (same(this.settings?.ui?.tts?.provider_id, this.settings?.ui?.tts?.model_id)) entries.push({key: 'tts', label: 'TTS', detail: 'TTS output model'});
          if (this.settings?.compaction && !this.settings.compaction.use_chat_model && same(this.settings.compaction.provider_id, this.settings.compaction.model_id)) entries.push({key: 'compaction', label: 'compaction', detail: 'Compaction model'});
          if (this.settings?.thinking && !this.settings.thinking.use_chat_model && same(this.settings.thinking.provider_id, this.settings.thinking.model_id)) entries.push({key: 'thinking', label: 'thinking', detail: 'Thinking helper model'});
          const chats = (this.state.chats || this.state.Chats || []).filter(chat => {
            if (chat?.Archived || chat?.archived) return false;
            return same(chat?.ProviderID || chat?.provider_id, chat?.ModelID || chat?.model_id);
          });
          if (chats.length) {
            const names = chats.slice(0, 4).map(chat => chat?.Title || chat?.title || chat?.ID || chat?.id || 'chat').join(', ');
            entries.push({key: 'chats', label: 'chat x' + chats.length, detail: 'Open chats: ' + names + (chats.length > 4 ? ', ...' : '')});
          }
          return entries;
        },
        modelUsageBadges(providerID, modelID) {
          return this.modelUsageEntries(providerID, modelID).map(item => item.label);
        },
        modelUsageSummary(providerID, modelID) {
          const entries = this.modelUsageEntries(providerID, modelID);
          return entries.length ? entries.map(item => item.detail).join('\n') : 'No current references';
        },
        modelUsageBadgesForModel(model) {
          return this.modelUsageBadges(model?.provider_id, model?.model_id);
        },
        labelForModelValue(value, fallback = '') {
          if (!value) return fallback;
          const model = (this.settings?.models || this.modelOptions || []).find(item => this.modelOptionValue(item) === value);
          if (model) return this.modelOptionLabel(model);
          let parts = [];
          try {
            parts = JSON.parse(String(value || '[]'));
          } catch (_) {
            parts = [];
          }
          return parts[1] || fallback;
        },
        ttsModelLabel() { return this.labelForModelValue(this.ttsModelValue(), 'First detected TTS model'); },
        decisionModelLabel() { return this.labelForModelValue(this.decisionModelValue(), 'The chat model'); },
        compactionModelLabel() {
          const value = this.compactionModelValue();
          if (value === 'chat') return 'Chat model';
          return this.labelForModelValue(value, 'Chat model');
        },
        thinkingModelLabel() { return this.thinkingModelValue() === 'chat' ? 'Chat model' : this.labelForModelValue(this.thinkingModelValue(), 'Chat model'); },
        defaultModelLabel() { return this.labelForModelValue(this.defaultModelValue(), 'No default model'); },
        setCompactionModelValue(value) {
          if (!this.settings?.compaction) return;
          if (value === 'chat') {
            this.settings.compaction.use_chat_model = true;
            this.settings.compaction.provider_id = '';
            this.settings.compaction.model_id = '';
            return;
          }
          let parts = [];
          try {
            parts = JSON.parse(String(value || '[]'));
          } catch (_) {
            parts = [];
          }
          this.settings.compaction.use_chat_model = false;
          this.settings.compaction.provider_id = parts[0] || '';
          this.settings.compaction.model_id = parts[1] || '';
        },
        thinkingModelValue() {
          const c = this.settings?.thinking || {};
          if (c.use_chat_model || (!c.provider_id && !c.model_id)) return 'chat';
          return JSON.stringify([c.provider_id || '', c.model_id || '']);
        },
        setThinkingModelValue(value) {
          if (!this.settings?.thinking) return;
          if (value === 'chat') {
            this.settings.thinking.use_chat_model = true;
            this.settings.thinking.provider_id = '';
            this.settings.thinking.model_id = '';
            return;
          }
          let parts = [];
          try {
            parts = JSON.parse(String(value || '[]'));
          } catch (_) {
            parts = [];
          }
          this.settings.thinking.use_chat_model = false;
          this.settings.thinking.provider_id = parts[0] || '';
          this.settings.thinking.model_id = parts[1] || '';
        },
        defaultModelValue() {
          const g = this.settings?.general || {};
          return JSON.stringify([g.default_provider || '', g.default_model || '']);
        },
        setDefaultModelValue(value) {
          if (!this.settings?.general) return;
          let parts = [];
          try {
            parts = JSON.parse(String(value || '[]'));
          } catch (_) {
            parts = [];
          }
          this.settings.general.default_provider = parts[0] || '';
          this.settings.general.default_model = parts[1] || '';
          if (this.settings.providers) {
            this.settings.providers.default_provider = this.settings.general.default_provider;
            this.settings.providers.default_model = this.settings.general.default_model;
          }
        },
        ensureDetectedDefaultModel() {
          if (!this.settings?.general || !Array.isArray(this.settings.models) || this.settings.models.length === 0) return;
          const current = this.defaultModelValue();
          if (this.settings.models.some(model => this.modelOptionValue(model) === current)) return;
          this.setDefaultModelValue(this.modelOptionValue(this.settings.models[0]));
        },
        settingsListRows(kind) {
          if (kind === 'providers') return this.providerRows();
		  if (kind === 'models') return this.filteredSettingsModelRows();
          if (kind === 'mcp') return this.settings?.mcp_servers || [];
          return [];
        },
        settingsItemTitle(kind, item) {
          if (kind === 'providers') return item.name || item.id || 'Provider';
          if (kind === 'models') return item.model_id || 'Model';
          if (kind === 'mcp') return item.name || item.id || 'MCP server';
          return item?.name || item?.id || 'Item';
        },
        settingsItemSubtitle(kind, item) {
          if (kind === 'providers') return (item.id || '-') + (item.base_url ? ' / ' + item.base_url : '');
		  if (kind === 'models') {
			const parts = [item.provider_label || item.provider_id || '-'];
			if (item.owned_by) parts.push(item.owned_by);
			if (item.context_window) parts.push(this.formatTokens(item.context_window) + ' context');
			if (item.custom && item.source_model_id) parts.push('uses ' + (item.source_provider_id || item.provider_id || '-') + ' / ' + item.source_model_id);
			return parts.join(' · ');
		  }
          if (kind === 'mcp') return (item.id || '-') + (item.url ? ' / ' + item.url : '');
          return '';
        },
		mcpRuntimeState(item) {
		  const id = String(item?.id || '');
		  return (this.settings?.mcp_runtime || []).find(state => state.id === id) || {id, status: item?.disabled ? 'disabled' : 'not_loaded'};
		},
		mcpRuntimeClass(item) {
		  return {connected: 'text-success', connecting: 'text-primary', error: 'text-danger', disabled: 'text-secondary'}[this.mcpRuntimeState(item).status] || 'text-secondary';
		},
		mcpRuntimeIcon(item) {
		  return {connected: 'bi-plug-fill', connecting: 'bi-arrow-repeat', error: 'bi-exclamation-triangle-fill', disabled: 'bi-pause-circle'}[this.mcpRuntimeState(item).status] || 'bi-plug';
		},
		mcpRuntimeSummary(item) {
		  const state = this.mcpRuntimeState(item);
		  if (state.status === 'connected') {
			const offered = Number(state.tool_count || 0) + ' tools · ' + Number(state.resource_count || 0) + ' resources · ' + Number(state.prompt_count || 0) + ' prompts';
			return 'Connected · ' + offered;
		  }
		  if (state.status === 'connecting') return 'Connecting…';
		  if (state.status === 'error') return 'Error · ' + (state.last_error || 'Connection failed');
		  if (state.status === 'disabled') return 'Disabled';
		  if (state.status === 'not_loaded') return 'Not loaded';
		  return 'Disconnected';
		},
		mcpRuntimeTitle(item) {
		  const state = this.mcpRuntimeState(item);
		  const lines = [this.mcpRuntimeSummary(item)];
		  if (state.resource_template_count) lines.push(state.resource_template_count + ' resource templates');
		  if (state.session_id) lines.push('Session ' + state.session_id);
		  return lines.join('\n');
		},
        settingsItemBadges(kind, item) {
          const badges = [];
          if (kind === 'providers' && item.default) badges.push('default');
          if (kind === 'providers') badges.push(this.promptProgressBadge(item));
		  if (kind === 'providers') badges.push(...this.providerOfferingBadges(item.id));
		  if (kind === 'models' && this.settings?.general?.default_provider === item.provider_id && this.settings?.general?.default_model === item.model_id) badges.push('default');
		  if (kind === 'models') badges.push(item.custom ? 'custom' : 'detected');
		  if (kind === 'models') badges.push(...this.modelCapabilityBadges(item));
          if (kind === 'models' && item.backing_detected === false) badges.push('source missing');
          if (kind === 'models') badges.push(...this.modelUsageBadges(item.provider_id, item.model_id).filter(label => label !== 'default'));
          if (kind === 'mcp') badges.push(item.always_load ? 'tools always loaded' : 'tools on demand');
          if (item.disabled) badges.push('disabled');
          return badges.filter(Boolean);
        },
        promptProgressState(item) {
          if (!item) return {label: 'Unknown', detail: 'Prompt progress has not been checked yet.'};
          const mode = String(item.prompt_progress_mode || 'auto').trim().toLowerCase() || 'auto';
          if (mode === 'disabled') return {label: 'Disabled', detail: 'Prompt progress is disabled for this provider.'};
          if (!item.prompt_progress_probed) return {label: 'Unknown', detail: 'Koder will try prompt progress on the next test, save, or model request.'};
		  const observed = item.prompt_progress_checked_at ? ' Observed ' + new Date(item.prompt_progress_checked_at).toLocaleString() + '.' : '';
          if (item.prompt_progress_supported) return {label: 'Supported', detail: 'This provider accepts return_progress and can stream prompt preprocessing progress.' + observed};
          return {label: 'Unsupported', detail: 'This provider rejected return_progress; Koder will omit it.' + observed};
        },
        promptProgressBadge(item) {
          const state = this.promptProgressState(item).label.toLowerCase();
          return 'prompt ' + state;
        },
        editSettingsItem(kind, id) {
          if (kind === 'providers') { this.editProvider(id); return; }
		  if (kind === 'models') { this.openSettingsModel(id); return; }
          if (kind === 'mcp') this.editMCPServer(id);
        },
        addSettingsItem(kind) {
          if (kind === 'providers') { this.addProvider(); return; }
          if (kind === 'models') { this.addModelConfig(); return; }
          if (kind === 'mcp') this.addMCPServer();
        },
        deleteSettingsItem(kind, id) {
          if (kind === 'providers') { this.deleteProvider(id); return; }
          if (kind === 'models') { this.deleteModelConfig(id); return; }
          if (kind === 'mcp') this.deleteMCPServer(id);
        },
		setSettingsItemEnabled(kind, item, event) {
			const input = event?.currentTarget;
			const enabled = !!input?.checked;
			if (kind === 'providers') { this.setProviderEnabled(item, enabled, input); return; }
			if (kind === 'mcp') this.setMCPServerEnabled(item, enabled, input);
		},
		modelConfigRows() { return this.settings?.model_configs || []; },
		settingsModelRows() {
		  const options = Array.isArray(this.settings?.models) ? this.settings.models : [];
		  const rows = new Map();
		  for (const option of options) {
			if (option?.detected && !option.custom) rows.set(this.modelOptionValue(option), Object.assign({}, option, {custom: false, editable: false}));
		  }
		  for (const config of this.modelConfigRows()) {
			const sourceProviderID = config.source_provider_id || config.provider_id || '';
			const sourceModelID = config.source_model_id || '';
			const source = options.find(option => !option.custom && option.provider_id === sourceProviderID && option.model_id === sourceModelID) || {};
			const provider = this.providerRows().find(item => item.id === config.provider_id) || {};
			const row = Object.assign({}, source, config, {
			  provider_id: config.provider_id || '',
			  provider_label: provider.name || config.provider_id || '',
			  model_id: config.model_id || '',
			  source_provider_id: sourceProviderID,
			  source_model_id: sourceModelID,
			  context_window: Number(config.context_window || source.context_window || 32768),
			  custom: true,
			  detected: false,
			  editable: true,
			  backing_detected: !!source.model_id,
			});
			rows.set(this.modelOptionValue(row), row);
		  }
		  return Array.from(rows.values()).sort((a, b) => {
			const provider = String(a.provider_label || a.provider_id || '').localeCompare(String(b.provider_label || b.provider_id || ''));
			if (provider) return provider;
			if (!!a.custom !== !!b.custom) return a.custom ? -1 : 1;
			return String(a.model_id || '').localeCompare(String(b.model_id || ''));
		  });
		},
		settingsModelCountSummary() {
		  const rows = this.settingsModelRows();
		  const custom = rows.filter(item => item.custom).length;
		  return rows.length + ' available' + (custom ? ' · ' + custom + ' custom' : '');
		},
		filteredSettingsModelRows() {
		  const query = String(this.settingsModelQuery || '').trim().toLowerCase();
		  const rows = this.settingsModelRows();
		  if (!query) return rows;
		  return rows.filter(model => [model.provider_id, model.provider_label, model.model_id, model.source_provider_id, model.source_model_id, model.owned_by, ...this.modelCapabilityBadges(model)].filter(Boolean).join(' ').toLowerCase().includes(query));
		},
		settingsModelTree() {
		  const allRows = this.settingsModelRows();
		  const visibleRows = this.filteredSettingsModelRows();
		  const providers = new Map();
		  const ensureProvider = (id, label = '') => {
			if (!providers.has(id)) providers.set(id, {id, label: label || id || 'Unknown provider', models: new Map()});
			return providers.get(id);
		  };
		  const ensureBase = (provider, modelID) => {
			if (!provider.models.has(modelID)) {
			  const detected = allRows.find(row => !row.custom && row.provider_id === provider.id && row.model_id === modelID);
			  provider.models.set(modelID, {id: modelID, detected: detected || null, variants: []});
			}
			return provider.models.get(modelID);
		  };
		  for (const row of visibleRows) {
			const sourceProviderID = String(row.custom ? (row.source_provider_id || row.provider_id) : row.provider_id || '').trim();
			const sourceModelID = String(row.custom ? (row.source_model_id || row.model_id) : row.model_id || '').trim();
			const configuredProvider = this.providerRows().find(item => item.id === sourceProviderID) || {};
			const provider = ensureProvider(sourceProviderID, configuredProvider.name || row.provider_label || sourceProviderID);
			const base = ensureBase(provider, sourceModelID);
			if (row.custom) base.variants.push(row); else base.detected = row;
		  }
		  return Array.from(providers.values()).map(provider => {
			provider.models = Array.from(provider.models.values()).map(model => {
			  model.variants.sort((a, b) => String(a.model_id || '').localeCompare(String(b.model_id || '')));
			  return model;
			}).sort((a, b) => String(a.id).localeCompare(String(b.id)));
			provider.count = provider.models.reduce((count, model) => count + 1 + model.variants.length, 0);
			return provider;
		  }).sort((a, b) => String(a.label).localeCompare(String(b.label)));
		},
		modelCapabilityBadges(model) {
		  const badges = [];
		  if (model?.capabilities_known && model?.supports_chat !== false) badges.push('Chat');
		  if (model?.supports_tools) badges.push('Tools');
		  if (model?.supports_images) badges.push('Vision');
		  if (model?.supports_pdfs) badges.push('PDF');
		  if (model?.supports_json) badges.push('JSON');
		  if (model?.supports_reasoning) badges.push('Reasoning');
		  if (model?.supports_stt) badges.push('STT');
		  if (model?.supports_tts) badges.push('TTS');
		  if (model?.supports_decisions) badges.push('Decisions');
		  return badges;
		},
		openSettingsModel(key) {
		  const item = this.settingsModelRows().find(row => this.modelConfigKey(row) === key);
		  if (!item) return;
		  if (item.custom) { this.editModelConfig(key); return; }
		  this.modelDetails = Object.assign({}, item);
		  this.showModelDetails = true;
		},
		closeModelDetails() { this.showModelDetails = false; this.modelDetails = null; },
		createCustomModelFromDetected(model) {
		  if (!model?.provider_id || !model?.model_id) return;
		  const providerID = model.provider_id;
		  const sourceModelID = model.model_id;
		  this.modelConfigDraft = this.normalizeModelSettingsDraft({
			original_provider_id: '', original_model_id: '', provider_id: providerID,
			model_id: this.uniqueCustomModelID(providerID, sourceModelID),
			source_provider_id: providerID, source_model_id: sourceModelID,
			context_window: Number(model.context_window || 32768), custom: true, editable: true,
			model_preset: 'auto', model_options: {}, extra_body: {}
		  });
		  this.modelConfigDraft.extra_body_text = this.formatModelExtraBodyText(this.modelConfigDraft.extra_body);
		  this.modelConfigExtraBodyOpen = false;
		  this.modelConfigStatus = 'Choose a custom name and override only the parameters you need.';
		  this.modelConfigStatusKind = 'secondary';
		  this.closeModelDetails();
		  this.showModelConfigEditor = true;
		},
        modelConfigKey(item) { return JSON.stringify([item?.provider_id || '', item?.model_id || '']); },
        modelConfigIsDefault(item) {
          return !!(item && this.settings?.general?.default_provider === item.provider_id && this.settings?.general?.default_model === item.model_id);
        },
        setModelConfigAsDefault(item) {
          if (!item?.provider_id || !item?.model_id) return;
          this.setDefaultModelValue(this.modelOptionValue(item));
        },
        addOrUpdateModelConfig(providerID, modelID, values = {}) {
          if (!this.settings || !providerID || !modelID) return;
          if (!Array.isArray(this.settings.model_configs)) this.settings.model_configs = [];
          const existing = this.settings.model_configs.find(item => item.provider_id === providerID && item.model_id === modelID);
          const next = Object.assign({
            original_provider_id: providerID,
            original_model_id: modelID,
            provider_id: providerID,
            model_id: modelID,
            source_provider_id: providerID,
            source_model_id: modelID,
            custom: true,
            editable: true,
            context_window: 32768,
            model_preset: 'auto',
            model_options: {},
            temperature: null,
            top_p: null,
            min_p: null,
            top_k: 0,
            repeat_penalty: null,
            thinking_mode: 'auto',
            thinking_budget: 0,
            reasoning_effort: '',
            extra_body: {},
            extra_body_text: '{}'
          }, existing || {}, values, {provider_id: providerID, model_id: modelID});
          next.extra_body_text = this.formatModelExtraBodyText(next.extra_body);
          if (existing) Object.assign(existing, next); else this.settings.model_configs.push(next);
          this.settings.model_configs.sort((a, b) => (String(a.provider_id || '') + '\0' + String(a.model_id || '')).localeCompare(String(b.provider_id || '') + '\0' + String(b.model_id || '')));
        },
        addModelConfig() {
          const source = (this.settings?.models || []).find(model => model.detected) || {};
          const providerID = source.provider_id || '';
          const sourceModelID = source.model_id || '';
          this.modelConfigDraft = this.normalizeModelSettingsDraft({original_provider_id: '', original_model_id: '', provider_id: providerID, model_id: this.uniqueCustomModelID(providerID, sourceModelID), source_provider_id: providerID, source_model_id: sourceModelID, custom: true, editable: true, extra_body: {}});
          this.modelConfigDraft.extra_body_text = this.formatModelExtraBodyText(this.modelConfigDraft.extra_body);
          this.modelConfigExtraBodyOpen = false;
          this.modelConfigStatus = ''; this.modelConfigStatusKind = 'secondary'; this.showModelConfigEditor = true;
        },
        duplicateModelConfig(key) {
          const item = this.modelConfigRows().find(row => this.modelConfigKey(row) === key);
          if (!item) return;
          this.modelConfigDraft = this.duplicateModelDraft(item);
          this.modelConfigDraft.extra_body_text = this.formatModelExtraBodyText(this.modelConfigDraft.extra_body);
          this.modelConfigExtraBodyOpen = this.modelExtraBodyHasContent(this.modelConfigDraft.extra_body);
          this.modelConfigStatus = 'Duplicated model settings under a new name. Save to keep it.'; this.modelConfigStatusKind = 'secondary';
          this.showModelConfigEditor = true;
        },
        editModelConfig(key) {
          const item = this.modelConfigRows().find(row => this.modelConfigKey(row) === key);
          if (!item) return;
          this.modelConfigDraft = this.normalizeModelSettingsDraft(JSON.parse(JSON.stringify(Object.assign({
            original_provider_id: item.provider_id || '',
            original_model_id: item.model_id || '',
            context_window: 32768,
            model_preset: 'auto',
            model_options: {},
            thinking_mode: 'auto',
            extra_body: {}
          }, item))));
          this.modelConfigDraft.extra_body_text = this.formatModelExtraBodyText(this.modelConfigDraft.extra_body);
          this.modelConfigExtraBodyOpen = this.modelExtraBodyHasContent(this.modelConfigDraft.extra_body);
          this.modelConfigStatus = ''; this.modelConfigStatusKind = 'secondary'; this.showModelConfigEditor = true;
        },
        closeModelConfigEditor() { this.showModelConfigEditor = false; this.modelConfigDraft = null; this.modelConfigExtraBodyOpen = false; this.modelConfigStatus = ''; this.modelConfigStatusKind = 'secondary'; },
        saveModelConfig() {
          if (!this.settings || !this.modelConfigDraft) return;
          // A custom model is listed under the provider of the model it is based on.
          const sourceProviderID = String(this.modelConfigDraft.source_provider_id || this.modelConfigDraft.provider_id || '').trim();
          const providerID = sourceProviderID;
          const modelID = String(this.modelConfigDraft.model_id || '').trim();
          const sourceModelID = String(this.modelConfigDraft.source_model_id || '').trim();
          if (!modelID || !sourceProviderID || !sourceModelID) {
            this.modelConfigStatus = 'A name and a base model are required'; this.modelConfigStatusKind = 'danger';
            return;
          }
          const contextWindow = Number(this.modelConfigDraft.context_window || 0);
          if (contextWindow <= 0) {
            this.modelConfigStatus = 'Context window must be greater than zero'; this.modelConfigStatusKind = 'danger';
            return;
          }
          let extraBody = {};
          try {
            extraBody = this.parseModelExtraBodyText(this.modelConfigDraft.extra_body_text);
          } catch (err) {
            this.modelConfigStatus = err.message || 'Custom request JSON is invalid'; this.modelConfigStatusKind = 'danger';
            this.modelConfigExtraBodyOpen = true;
            return;
          }
          const originalKey = JSON.stringify([this.modelConfigDraft.original_provider_id || providerID, this.modelConfigDraft.original_model_id || modelID]);
          const rows = this.modelConfigRows().filter(item => this.modelConfigKey(item) !== originalKey && this.modelConfigKey(item) !== JSON.stringify([providerID, modelID]));
          rows.push(Object.assign({}, this.modelConfigDraft, {
            original_provider_id: providerID,
            original_model_id: modelID,
            provider_id: providerID,
            model_id: modelID,
            source_provider_id: sourceProviderID,
            source_model_id: sourceModelID,
            custom: true,
            editable: true,
            context_window: contextWindow,
            model_preset: String(this.modelConfigDraft.model_preset || 'auto').trim() || 'auto',
            model_options: this.normalizedModelOverlayOptions(this.modelConfigDraft),
            temperature: this.blankableNumber(this.modelConfigDraft.temperature),
            top_p: this.blankableNumber(this.modelConfigDraft.top_p),
            min_p: this.blankableNumber(this.modelConfigDraft.min_p),
            top_k: Number(this.modelConfigDraft.top_k || 0),
            repeat_penalty: this.blankableNumber(this.modelConfigDraft.repeat_penalty),
            thinking_mode: String(this.modelConfigDraft.thinking_mode || 'auto').trim() || 'auto',
            thinking_budget: Number(this.modelConfigDraft.thinking_budget || 0),
            reasoning_effort: String(this.modelConfigDraft.reasoning_effort || '').trim().toLowerCase(),
            extra_body: extraBody,
            extra_body_text: this.formatModelExtraBodyText(extraBody)
          }));
          rows.sort((a, b) => (String(a.provider_id || '') + '\0' + String(a.model_id || '')).localeCompare(String(b.provider_id || '') + '\0' + String(b.model_id || '')));
          this.settings.model_configs = rows;
          this.modelConfigStatus = 'Saved model'; this.modelConfigStatusKind = 'success';
          this.showModelConfigEditor = false;
        },
        modelExtraBodyHasContent(value) {
          return !!(value && typeof value === 'object' && !Array.isArray(value) && Object.keys(value).length);
        },
        formatModelExtraBodyText(value) {
          if (!this.modelExtraBodyHasContent(value)) return '{}';
          return JSON.stringify(value, null, 2);
        },
        parseModelExtraBodyText(text) {
          const raw = String(text || '').trim();
          if (!raw) return {};
          const parsed = JSON.parse(raw);
          if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw new Error('Custom request JSON must be an object');
          return parsed;
        },
        async deleteModelConfig(key) {
          if (!this.settings || !key) return;
          const item = this.modelConfigRows().find(row => this.modelConfigKey(row) === key);
          const usage = item ? this.modelUsageEntries(item.provider_id, item.model_id) : [];
          const message = usage.length
            ? 'Delete this model setting?\n\nCurrently used by:\n- ' + usage.map(entry => entry.detail).join('\n- ')
            : 'Delete this model setting?';
          if (!await this.requestConfirmation({title: 'Delete model setting?', message, confirmLabel: 'Delete', danger: true})) return;
          this.settings.model_configs = this.modelConfigRows().filter(item => this.modelConfigKey(item) !== key);
          if (item && this.settings?.general?.default_provider === item.provider_id && this.settings?.general?.default_model === item.model_id) {
            const replacement = (this.settings.models || []).find(model => this.modelOptionValue(model) !== this.modelOptionValue(item) && model.supports_chat !== false);
            this.setDefaultModelValue(replacement ? this.modelOptionValue(replacement) : '');
          }
          if (item && this.settings?.ui?.tts?.provider_id === item.provider_id && this.settings.ui.tts.model_id === item.model_id) {
            this.settings.ui.tts.provider_id = '';
            this.settings.ui.tts.model_id = '';
          }
          if (item && this.settings?.compaction?.provider_id === item.provider_id && this.settings.compaction.model_id === item.model_id) {
            this.settings.compaction.use_chat_model = true;
            this.settings.compaction.provider_id = '';
            this.settings.compaction.model_id = '';
          }
          if (item && this.settings?.thinking?.provider_id === item.provider_id && this.settings.thinking.model_id === item.model_id) {
            this.settings.thinking.use_chat_model = true;
            this.settings.thinking.provider_id = '';
            this.settings.thinking.model_id = '';
          }
        },
        skillRows() {
          const query = String(this.settingsSkillQuery || '').trim().toLowerCase();
          const rows = this.settings?.skills?.items || [];
          if (!query) return rows;
          return rows.filter(item => [item.name, item.display_name, item.description, item.short_description, item.scope, item.path].some(value => String(value || '').toLowerCase().includes(query)));
        },
        skillGroups() {
          const labels = {project: 'Project', user: 'Shared', managed: 'Built-in'};
          const groups = new Map();
          for (const item of this.skillRows()) {
            const scope = String(item.scope || 'project');
            if (!groups.has(scope)) groups.set(scope, {id: scope, label: labels[scope] || scope, items: []});
            groups.get(scope).items.push(item);
          }
          return ['project', 'user', 'managed'].filter(scope => groups.has(scope)).map(scope => groups.get(scope));
        },
        skillStatus(item) {
          if (!item?.valid) return item?.error || 'Invalid';
          if (!item?.enabled) return 'Disabled';
          if (!item?.effective) return 'Shadowed by a higher-priority skill';
          return 'Available';
        },
        skillStatusClass(item) {
          if (!item?.valid) return 'text-bg-danger';
          if (!item?.enabled || !item?.effective) return 'text-bg-secondary';
          return 'text-bg-success';
        },
        setSkillEnabled(item, enabled) {
          if (!this.settings?.skills || !item) return;
          const path = String(item.canonical_path || item.path || '');
          const disabled = new Set(this.settings.skills.disabled_paths || []);
          if (enabled) disabled.delete(path); else disabled.add(path);
          this.settings.skills.disabled_paths = Array.from(disabled);
          item.enabled = enabled;
        },
        refreshSkills() {
          if (this.settingsDirty()) {
            this.showToast('Save or discard settings changes before refreshing skills');
            return;
          }
          this.rpc('skills_state', {}).then(state => {
            this.settings.skills = state;
            this.settingsBaselineJSON = this.settingsSnapshotJSON();
          }).catch(err => this.showToast(err.message));
        },
        openSkillInspector(item) {
          if (!item?.path) return;
          this.showSkillInspector = true; this.skillInspection = {skill: item, content: '', files: []}; this.skillInspectionLoading = true;
          this.rpc('skill_inspect', {path: item.canonical_path || item.path}).then(result => {
            this.skillInspection = result;
          }).catch(err => {
            this.skillInspection = {skill: item, content: '', files: [], error: err.message};
          }).finally(() => { this.skillInspectionLoading = false; });
        },
        closeSkillInspector() { this.showSkillInspector = false; this.skillInspection = null; this.skillInspectionLoading = false; },
        skillMarkdownBody(content) {
          const source = String(content || '').replace(/^\uFEFF/, '');
          if (!source.startsWith('---')) return source;
          const match = source.match(/^---\s*\n[\s\S]*?\n---\s*\n?/);
          return match ? source.slice(match[0].length) : source;
        },
        formatSkillFileSize(size) {
          const bytes = Number(size || 0);
          if (bytes < 1024) return bytes + ' B';
          if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + ' KiB';
          return (bytes / (1024 * 1024)).toFixed(1) + ' MiB';
        },
        mcpRows() { return this.settings?.mcp_servers || []; },
        addMCPServer() {
          this.mcpDraft = {original_id: '', id: '', name: '', url: '', headers: {}, disabled: false, startup_timeout: '', request_timeout: '', disable_standalone_sse: false, bearer_token: '', bearer_token_env: '', always_load: false};
          this.mcpHeadersText = '{}'; this.mcpStatus = ''; this.mcpStatusKind = 'secondary'; this.showMCPEditor = true;
        },
        editMCPServer(id) {
          const item = this.mcpRows().find(server => server.id === id);
          if (!item) return;
          this.mcpDraft = JSON.parse(JSON.stringify(Object.assign({original_id: id, headers: {}}, item, {original_id: id})));
          this.mcpHeadersText = JSON.stringify(this.mcpDraft.headers || {}, null, 2);
          this.mcpStatus = ''; this.mcpStatusKind = 'secondary'; this.showMCPEditor = true;
        },
        closeMCPEditor() { this.showMCPEditor = false; this.mcpDraft = null; this.mcpStatus = ''; this.mcpStatusKind = 'secondary'; this.mcpTesting = false; this.mcpSaving = false; },
        mcpDraftPayload() {
          if (!this.mcpDraft) return null;
          let headers = {};
          try {
            headers = this.mcpHeadersText.trim() ? JSON.parse(this.mcpHeadersText) : {};
          } catch (err) {
            this.mcpStatus = 'Invalid headers JSON: ' + err.message; this.mcpStatusKind = 'danger';
            return null;
          }
          if (!headers || Array.isArray(headers) || typeof headers !== 'object') {
            this.mcpStatus = 'Headers JSON must be an object'; this.mcpStatusKind = 'danger';
            return null;
          }
          const id = String(this.mcpDraft.id || '').trim();
          if (!id) {
            this.mcpStatus = 'Server ID is required'; this.mcpStatusKind = 'danger';
            return null;
          }
          const cleanHeaders = {};
          for (const [key, value] of Object.entries(headers)) cleanHeaders[key] = String(value);
          const payload = Object.assign({}, this.mcpDraft, {id, headers: cleanHeaders});
          if (String(payload.url || '').trim().toLowerCase().startsWith('stdio:')) {
            payload.headers = {};
            payload.bearer_token = '';
            payload.bearer_token_env = '';
            payload.disable_standalone_sse = false;
          }
          delete payload.original_id;
          return payload;
        },
        mcpProbeSummary(result, prefix = 'Connected') {
          return prefix + ': ' + Number(result?.tool_count || 0) + ' tools, ' + Number(result?.resource_count || 0) + ' resources, ' + Number(result?.resource_template_count || 0) + ' resource templates, and ' + Number(result?.prompt_count || 0) + ' prompts.';
        },
        testMCPServer() {
          const payload = this.mcpDraftPayload(); if (!payload) return;
          this.mcpTesting = true; this.mcpStatus = 'Testing connection…'; this.mcpStatusKind = 'secondary';
          this.rpc('test_mcp_server', payload).then(result => {
            this.mcpStatus = this.mcpProbeSummary(result, 'Test passed'); this.mcpStatusKind = 'success';
          }).catch(err => { this.mcpStatus = err.message; this.mcpStatusKind = 'danger'; }).finally(() => { this.mcpTesting = false; });
        },
        saveMCPServer() {
          const payload = this.mcpDraftPayload(); if (!payload) return;
          this.mcpSaving = true; this.mcpStatus = 'Testing and saving…'; this.mcpStatusKind = 'secondary';
          this.rpc('save_mcp_server', payload).then(result => {
			this.applyMCPMutation(result);
            this.showMCPEditor = false;
            this.showToast(this.mcpProbeSummary(result.runtime, 'MCP server saved'));
          }).catch(err => { this.mcpStatus = err.message; this.mcpStatusKind = 'danger'; }).finally(() => { this.mcpSaving = false; });
        },
        async deleteMCPServer(id) {
          if (!this.settings || !id || !await this.requestConfirmation({title: 'Delete MCP server?', message: 'Delete this MCP server configuration?', confirmLabel: 'Delete', danger: true})) return;
		  this.rpc('delete_mcp_server', {server_id: id}).then(result => {
			this.applyMCPMutation(result);
			this.showToast('MCP server deleted');
		  }).catch(err => this.showToast(err.message));
        },
		applyMCPMutation(result) {
			const preferences = result?.preferences || {};
			const patch = {};
			for (const key of ['mcp_servers', 'mcp_runtime']) {
				if (preferences[key] !== undefined) patch[key] = preferences[key];
			}
			this.commitImmediateSettings(patch);
			if (result?.state) this.applyState(result.state);
		},
		setMCPServerEnabled(item, enabled, input) {
			if (!item?.id) return;
			if (input) input.disabled = true;
			this.rpc('set_mcp_server_enabled', {server_id: item.id, enabled}).then(result => {
				this.applyMCPMutation(result);
				this.showToast((item.name || item.id) + (enabled ? ' enabled' : ' disabled'));
			}).catch(err => {
				if (input) input.checked = !item.disabled;
				this.showToast(err.message);
			}).finally(() => { if (input) input.disabled = false; });
		},
        toolDefaultRows() { return this.settings?.tool_defaults || []; },
        toolDefaultTool(item) { return item.tool || item.Tool || ''; },
        toolDefaultLabel(item) { return item.label || item.Label || this.toolDefaultTool(item); },
        toolDefaultGroupID(item) { return item.group || item.Group || this.toolDefaultTool(item); },
        toolDefaultGroupLabel(item) { return item.group_label || item.GroupLabel || this.toolDefaultGroupID(item); },
        toolDefaultEnabled(item) { return item.enabled ?? item.Enabled ?? true; },
        setToolDefaultEnabled(item, enabled) {
          if ('enabled' in item) item.enabled = enabled; else item.Enabled = enabled;
        },
        toolDefaultGroups() {
          const groups = new Map();
          for (const item of this.toolDefaultRows()) {
            const id = this.toolDefaultGroupID(item);
            if (!groups.has(id)) groups.set(id, {id, label: this.toolDefaultGroupLabel(item), items: []});
            groups.get(id).items.push(item);
          }
          return Array.from(groups.values()).map(group => {
            group.items.sort((a, b) => this.toolDefaultTool(a).localeCompare(this.toolDefaultTool(b)));
            return group;
          });
        },
        toolGroupEnabled(group) {
          const items = group?.items || [];
          return items.length > 0 && items.every(item => this.toolDefaultEnabled(item));
        },
        toolGroupPartial(group) {
          const items = group?.items || [];
          if (items.length === 0) return false;
          const enabled = items.filter(item => this.toolDefaultEnabled(item)).length;
          return enabled > 0 && enabled < items.length;
        },
        setToolGroupEnabled(group, enabled) {
          for (const item of group?.items || []) this.setToolDefaultEnabled(item, enabled);
        },
		saveSettings(closeEditor = '') {
          if (!this.settings) return;
          let payload;
          try {
            const source = JSON.parse(JSON.stringify(this.settings));
            payload = {
              general: source.general,
              ui: source.ui,
              browser: source.browser,
			  codex: source.codex,
			  claude: source.claude,
			  search: source.search,
              compaction: source.compaction,
              thinking: source.thinking,
              prompts: source.prompts,
              model_configs: (source.model_configs || []).map(model => {
                delete model.resolved_overlay;
                delete model.model_overlays;
                delete model.extra_body_text;
                return model;
              }),
              mcp_servers: source.mcp_servers,
              access: source.access,
              tool_defaults: source.tool_defaults,
              tool_permissions: source.tool_permissions ? {policy: source.tool_permissions.policy} : undefined,
			  skills: {
				disabled_paths: source.skills?.disabled_paths || [],
				catalog_max_chars: source.skills?.catalog_max_chars || 12000,
			  },
            };
          } catch (err) {
            this.settingsStatus = 'Invalid JSON: ' + err.message; this.settingsStatusKind = 'danger';
            return;
          }
          this.settingsSaving = true; this.settingsStatus = ''; this.settingsStatusKind = 'secondary';
          this.rpc('save_preferences', payload).then(state => {
            this.setSettingsState(state);
            this.theme = state?.ui?.theme || this.theme;
            this.applyTheme();
            this.settingsStatus = 'Saved settings'; this.settingsStatusKind = 'success';
			if (closeEditor === 'browser') this.closeBrowserEditor();
			if (closeEditor === 'codex') this.closeCodexEditor();
			if (closeEditor === 'claude') this.closeClaudeEditor();
          }).catch(err => { this.settingsStatus = err.message; this.settingsStatusKind = 'danger'; }).finally(() => { this.settingsSaving = false; });
        },
        resetPrompt(target) {
          this.rpc('reset_prompt', {target}).then(prompt => {
            const prompts = this.settings?.prompts || [];
            const idx = prompts.findIndex(item => item.target === target);
            if (idx >= 0) prompts[idx] = prompt; else prompts.push(prompt);
            this.settings.prompts = prompts;
            this.settingsStatus = 'Reset ' + target; this.settingsStatusKind = 'success';
          }).catch(err => { this.settingsStatus = err.message; this.settingsStatusKind = 'danger'; });
        }
      }
    }
    function preferenceKey(name) { return 'koder.' + name; }
    function readPreference(name, fallback) {
      try { return localStorage.getItem(preferenceKey(name)) || fallback; } catch (_) { return fallback; }
    }
    function writePreference(name, value) {
      try { localStorage.setItem(preferenceKey(name), String(value)); } catch (_) {}
    }
    function removePreference(name) {
      try { localStorage.removeItem(preferenceKey(name)); } catch (_) {}
    }
    function readTabPreference(name, fallback) {
      try { return sessionStorage.getItem(preferenceKey(name)) || fallback; } catch (_) { return fallback; }
    }
    function writeTabPreference(name, value) {
      try { sessionStorage.setItem(preferenceKey(name), String(value)); } catch (_) {}
    }
    function readJSONPreference(name, fallback) {
      try {
        const raw = localStorage.getItem(preferenceKey(name));
        if (!raw) return fallback;
        return JSON.parse(raw) || fallback;
      } catch (_) {
        return fallback;
      }
    }
    function writeJSONPreference(name, value) {
      try { localStorage.setItem(preferenceKey(name), JSON.stringify(value || {})); } catch (_) {}
    }
    function readHiddenMilestoneStatuses() {
      const saved = readJSONPreference('hiddenMilestoneStatuses', null);
      if (saved && typeof saved === 'object') return saved;
      const hideClosed = readPreference('hideClosedMilestones', 'false') === 'true';
      return hideClosed ? {completed: true, cancelled: true} : {};
    }
    function readHiddenChatStatuses() {
      const saved = readJSONPreference('hiddenChatStatuses', null);
      if (saved && typeof saved === 'object') return saved;
      return {archived: true};
    }
