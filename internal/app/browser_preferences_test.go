package app

import (
	"strings"
	"testing"

	"github.com/lkarlslund/koder/internal/config"
)

func TestBrowserPreferencesTurnEachEngineOnAlone(t *testing.T) {
	cfg := config.Default()
	prefs := nativeBrowserPreferencesFromConfig(cfg.Browser)
	if !prefs.Engines {
		t.Fatal("preferences should describe engines")
	}
	prefs.Chrome = NativeBrowserChrome{Enabled: true, Executable: " /opt/chrome ", Headed: true}
	prefs.UserChrome = NativeBrowserUserChrome{Enabled: true, Attach: ""}
	prefs.Obscura = NativeBrowserObscura{Enabled: false, Stealth: true}
	if err := applyNativeBrowserPreferences(&cfg, prefs); err != nil {
		t.Fatal(err)
	}
	b := cfg.Browser
	if b.Chrome != (config.BrowserChrome{Enabled: true, Executable: "/opt/chrome", Headed: true}) {
		t.Fatalf("chrome = %#v", b.Chrome)
	}
	if b.UserChrome != (config.BrowserUserChrome{Enabled: true, Attach: "auto"}) {
		t.Fatalf("your Chrome should attach automatically when no address is given: %#v", b.UserChrome)
	}
	if b.Obscura.Enabled || !b.Obscura.Stealth {
		t.Fatalf("obscura = %#v", b.Obscura)
	}
	if !b.Enabled {
		t.Fatal("the browser is on while any engine is")
	}

	round := nativeBrowserPreferencesFromConfig(b)
	if !round.Chrome.Enabled || !round.UserChrome.Enabled || round.Obscura.Enabled {
		t.Fatalf("preferences should read back the engines: %#v", round)
	}

	prefs.UserChrome.Attach = "chrome://inspect"
	if err := applyNativeBrowserPreferences(&cfg, prefs); err == nil || !strings.Contains(err.Error(), "address") {
		t.Fatalf("a bad Chrome address should be rejected, got %v", err)
	}
}

func TestBrowserPreferencesTurnEveryEngineOff(t *testing.T) {
	cfg := config.Default()
	prefs := nativeBrowserPreferencesFromConfig(cfg.Browser)
	prefs.Chrome.Enabled, prefs.UserChrome.Enabled, prefs.Obscura.Enabled = false, false, false
	if err := applyNativeBrowserPreferences(&cfg, prefs); err != nil {
		t.Fatal(err)
	}
	if cfg.Browser.Enabled || cfg.Browser.Chrome.Enabled || cfg.Browser.UserChrome.Enabled || cfg.Browser.Obscura.Enabled {
		t.Fatalf("every engine should be off: %#v", cfg.Browser)
	}
}
