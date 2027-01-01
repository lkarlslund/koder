const urlInput = document.getElementById("url");
const tokenInput = document.getElementById("token");
const stateBox = document.getElementById("state");

function showState(state) {
  if (!state) {
    return;
  }
  stateBox.className = "state " + (state.connected ? "on" : "off");
  stateBox.textContent = state.connected ? "Connected to Koder." : (state.error || "Not connected.");
}

async function load() {
  const stored = await chrome.storage.local.get({ koderURL: "", token: "" });
  let bundled = {};
  try {
    const response = await fetch(chrome.runtime.getURL("config.json"));
    if (response.ok) {
      bundled = await response.json();
    }
  } catch (_) {
    // No bundled settings.
  }
  urlInput.value = stored.koderURL || bundled.koderURL || "";
  tokenInput.value = stored.token || bundled.token || "";
  showState(await chrome.runtime.sendMessage({ type: "state" }));
}

document.getElementById("save").addEventListener("click", async () => {
  await chrome.storage.local.set({ koderURL: urlInput.value.trim(), token: tokenInput.value.trim() });
  stateBox.className = "state";
  stateBox.textContent = "Connecting…";
  await chrome.runtime.sendMessage({ type: "reconnect" });
  setTimeout(async () => showState(await chrome.runtime.sendMessage({ type: "state" })), 1000);
});

chrome.storage.onChanged.addListener((changes, area) => {
  if (area === "session" && changes.state) {
    showState(changes.state.newValue);
  }
});

load();
