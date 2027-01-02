// Koder's Chrome extension. It connects to Koder over one WebSocket and does
// what Koder asks: open, close and switch to tabs, and pass DevTools Protocol
// commands to the tabs it opened through chrome.debugger. It only ever
// touches tabs Koder opened, and the popups those tabs open; the rest of the
// browser stays out of Koder's sight.
//
// Koder sends {id, method, params}; the extension answers {id, result} or
// {id, error}, and sends {event, params} for what happens in Koder's tabs.

const PROTOCOL_VERSION = 1;
const KEEPALIVE_MS = 20000;
// Koder restarts take seconds; a short ceiling brings the extension back soon
// after, and a failed attempt to a local address costs nothing.
const MAX_BACKOFF_MS = 5000;

let socket = null;
let connected = false;
let backoff = 1000;
let reconnectTimer = null;
let keepaliveTimer = null;
let lastError = "";
// Tabs Koder opened or that its tabs opened. Kept in session storage so a
// restarted service worker still knows them.
let koderTabs = new Set();
let groupId = null;

async function loadTabs() {
  const stored = await chrome.storage.session.get({ koderTabs: [] });
  koderTabs = new Set(stored.koderTabs);
}

function saveTabs() {
  return chrome.storage.session.set({ koderTabs: [...koderTabs] });
}

async function settings() {
  const stored = await chrome.storage.local.get({ koderURL: "", token: "" });
  // A copy from Koder carries its address and pairing token, and says
  // whether it is the copy Koder keeps up to date.
  let bundled = {};
  try {
    const response = await fetch(chrome.runtime.getURL("config.json"));
    if (response.ok) {
      bundled = await response.json();
    }
  } catch (_) {
    // No bundled settings.
  }
  return {
    koderURL: stored.koderURL || bundled.koderURL || "",
    token: stored.token || bundled.token || "",
    managed: bundled.managed === true,
  };
}

// Koder rewrites its own copy of the extension when it is upgraded, and
// asks a copy running older files to reload them. It reloads once for each
// build Koder asks for, so a copy whose folder Koder does not update keeps
// working instead of reloading over and over.
async function update(build) {
  const { updateTried } = await chrome.storage.local.get({ updateTried: "" });
  if (!build || updateTried === build) {
    return;
  }
  await chrome.storage.local.set({ updateTried: build });
  chrome.runtime.reload();
}

function socketURL(koderURL) {
  const url = new URL(koderURL);
  url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
  url.pathname = "/api/browser-extension";
  url.search = "";
  url.hash = "";
  return url.toString();
}

async function connect() {
  if (socket || reconnectTimer) {
    return;
  }
  const { koderURL, token, managed } = await settings();
  if (!koderURL || !token) {
    setState(false, "Set Koder's address and pairing token in the extension's options.");
    return;
  }
  let ws;
  try {
    ws = new WebSocket(socketURL(koderURL));
  } catch (err) {
    setState(false, `Koder's address is not valid: ${err.message}`);
    return;
  }
  socket = ws;
  ws.onopen = () => {
    send({
      type: "hello",
      token,
      protocol: PROTOCOL_VERSION,
      version: chrome.runtime.getManifest().version,
      build: chrome.runtime.getManifest().version_name || "",
      managed,
      userAgent: navigator.userAgent,
    });
  };
  ws.onmessage = (message) => {
    let data;
    try {
      data = JSON.parse(message.data);
    } catch (_) {
      return;
    }
    if (data.type === "update") {
      update(data.build);
      return;
    }
    if (data.type === "welcome") {
      // A new connection is a new Koder browser session: tabs from an
      // earlier one, such as before the service worker restarted, are no
      // longer Koder's.
      releaseTabs();
      backoff = 1000;
      setState(true, "");
      startKeepalive();
      return;
    }
    if (data.id !== undefined && data.method) {
      handle(data);
    }
  };
  ws.onclose = (event) => {
    if (socket !== ws) {
      return;
    }
    socket = null;
    stopKeepalive();
    const reason = event.reason || (connected ? "Koder closed the connection." : "Koder is not reachable.");
    setState(false, reason);
    releaseTabs();
    scheduleReconnect();
  };
  ws.onerror = () => {
    // onclose follows with the details.
  };
}

function scheduleReconnect() {
  if (reconnectTimer) {
    return;
  }
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    connect();
  }, backoff);
  backoff = Math.min(backoff * 2, MAX_BACKOFF_MS);
}

// WebSocket traffic keeps the service worker alive.
function startKeepalive() {
  stopKeepalive();
  keepaliveTimer = setInterval(() => send({ type: "ping" }), KEEPALIVE_MS);
}

function stopKeepalive() {
  if (keepaliveTimer) {
    clearInterval(keepaliveTimer);
    keepaliveTimer = null;
  }
}

function setState(isConnected, error) {
  connected = isConnected;
  lastError = error;
  chrome.storage.session.set({ state: { connected, error } });
  chrome.action.setBadgeText({ text: isConnected ? "" : "off" });
  chrome.action.setBadgeBackgroundColor({ color: "#b3261e" });
}

function send(message) {
  if (socket && socket.readyState === WebSocket.OPEN) {
    socket.send(JSON.stringify(message));
  }
}

function emit(event, params) {
  send({ event, params });
}

// When Koder goes away, stop debugging its tabs, which removes Chrome's
// "started debugging this browser" bar, and forget them: a new Koder
// starts with no tabs. The tabs themselves stay open.
async function releaseTabs() {
  const tabs = [...koderTabs];
  koderTabs.clear();
  groupId = null;
  await saveTabs();
  for (const tabId of tabs) {
    chrome.debugger.detach({ tabId }).catch(() => {});
  }
}

async function handle(request) {
  try {
    const result = await run(request.method, request.params || {});
    send({ id: request.id, result: result === undefined ? {} : result });
  } catch (err) {
    send({ id: request.id, error: String((err && err.message) || err) });
  }
}

function ownTab(tabId) {
  if (!koderTabs.has(tabId)) {
    throw new Error(`tab ${tabId} is not one of Koder's tabs`);
  }
}

function tabInfo(tab) {
  return {
    tabId: tab.id,
    openerTabId: tab.openerTabId,
    url: tab.pendingUrl || tab.url || "",
    title: tab.title || "",
  };
}

async function groupTab(tabId) {
  try {
    if (groupId !== null) {
      await chrome.tabs.group({ groupId, tabIds: [tabId] });
      return;
    }
  } catch (_) {
    groupId = null;
  }
  try {
    groupId = await chrome.tabs.group({ tabIds: [tabId] });
    await chrome.tabGroups.update(groupId, { title: "Koder", color: "purple" });
  } catch (_) {
    // Tab groups are not available everywhere, such as in headless Chrome.
  }
}

async function run(method, params) {
  switch (method) {
    case "browser.version":
      return { userAgent: navigator.userAgent, version: navigator.userAgentData?.brands?.find((b) => b.brand === "Google Chrome" || b.brand === "Chromium")?.version || "" };
    case "tabs.list": {
      const tabs = await Promise.all([...koderTabs].map((tabId) => chrome.tabs.get(tabId).catch(() => null)));
      return { tabs: tabs.filter(Boolean).map(tabInfo) };
    }
    case "tabs.create": {
      const tab = await chrome.tabs.create({ url: params.url || "about:blank", active: !!params.active });
      koderTabs.add(tab.id);
      await saveTabs();
      await groupTab(tab.id);
      return tabInfo(tab);
    }
    case "tabs.release":
      // Koder stopped driving the browser; its tabs are no longer Koder's.
      await releaseTabs();
      return {};
    case "tabs.remove":
      ownTab(params.tabId);
      await chrome.tabs.remove(params.tabId);
      return {};
    case "tabs.activate": {
      ownTab(params.tabId);
      const tab = await chrome.tabs.update(params.tabId, { active: true });
      await chrome.windows.update(tab.windowId, { focused: true });
      return {};
    }
    case "debugger.attach":
      ownTab(params.tabId);
      await chrome.debugger.attach({ tabId: params.tabId }, "1.3");
      return {};
    case "debugger.detach":
      ownTab(params.tabId);
      await chrome.debugger.detach({ tabId: params.tabId }).catch(() => {});
      return {};
    case "debugger.send": {
      ownTab(params.tabId);
      const target = { tabId: params.tabId };
      if (params.sessionId) {
        target.sessionId = params.sessionId;
      }
      return await chrome.debugger.sendCommand(target, params.method, params.params || {});
    }
    default:
      throw new Error(`unknown method ${method}`);
  }
}

chrome.debugger.onEvent.addListener((source, method, params) => {
  if (!koderTabs.has(source.tabId)) {
    return;
  }
  emit("debugger.event", { tabId: source.tabId, sessionId: source.sessionId, method, params });
});

chrome.debugger.onDetach.addListener((source, reason) => {
  if (!koderTabs.has(source.tabId)) {
    return;
  }
  emit("debugger.detached", { tabId: source.tabId, reason });
});

chrome.tabs.onCreated.addListener(async (tab) => {
  // A popup from one of Koder's tabs is Koder's too.
  if (tab.openerTabId === undefined || !koderTabs.has(tab.openerTabId) || koderTabs.has(tab.id)) {
    return;
  }
  koderTabs.add(tab.id);
  await saveTabs();
  emit("tabs.created", tabInfo(tab));
});

chrome.tabs.onUpdated.addListener((tabId, change, tab) => {
  if (!koderTabs.has(tabId) || (change.url === undefined && change.title === undefined)) {
    return;
  }
  emit("tabs.updated", tabInfo(tab));
});

chrome.tabs.onRemoved.addListener(async (tabId) => {
  if (!koderTabs.delete(tabId)) {
    return;
  }
  await saveTabs();
  emit("tabs.removed", { tabId });
});

// The options page asks for the state and for a reconnect after a change.
chrome.runtime.onMessage.addListener((message, _sender, reply) => {
  if (message.type === "state") {
    reply({ connected, error: lastError });
    return false;
  }
  if (message.type === "reconnect") {
    backoff = 1000;
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    if (socket) {
      const old = socket;
      socket = null;
      old.close();
      releaseTabs();
    }
    connect().then(() => reply({ ok: true }));
    return true;
  }
  return false;
});

// Chrome starts an extension's service worker only for an event it
// listens to: these start it when Chrome starts and when the extension is
// installed, updated or reloaded, and an alarm wakes a stopped one so it
// reconnects. Chrome may clear alarms on those occasions, so each start
// sets it again.
chrome.runtime.onStartup.addListener(() => {});
chrome.runtime.onInstalled.addListener(() => {});
chrome.alarms.create("koder-connect", { periodInMinutes: 0.5 });
chrome.alarms.onAlarm.addListener((alarm) => {
  if (alarm.name === "koder-connect") {
    connect();
  }
});

loadTabs().then(connect);
