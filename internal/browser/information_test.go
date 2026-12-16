package browser

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/browserapi"
)

func TestNormalizeTaskLinksDropsJunkAndOtherSites(t *testing.T) {
	links := []taskLink{
		{URL: "/rail?utm_source=nav", Label: "High-speed rail"},
		{URL: "/rail/", Label: "duplicate after canonicalizing"},
		{URL: "https://blog.example.com/airport", Label: "New airport"},
		{URL: "https://twitter.com/share?url=https://www.example.com/rail", Label: "Tweet"},
		{URL: "https://wa.me/?text=https://www.example.com/rail", Label: "WhatsApp"},
		{URL: "/privacy-policy", Label: "Privacy"},
		{URL: "/w/index.php?title=Rail&action=info", Label: "Page information"},
		{URL: "https://www.cloudflare.com/careers/?utm_source=challenge", Label: "Careers"},
		{URL: "https://other.org/rail", Label: "Rail elsewhere"},
		{URL: "/press/2026-rail", Label: "Press"},
		{URL: "/account/", Label: "Account"},
		{URL: "/wiki/Air_pressure", Label: "Air pressure on the rail"},
	}
	got := normalizeTaskLinks("https://www.example.com/start", links, map[string]bool{}, "rail airport", linkScope{site: "example.com"}, taskCandidateLimit)
	var urls []string
	for _, link := range got {
		urls = append(urls, link.URL)
	}
	// "airport" is on fewer links than "rail", so it weighs more.
	want := []string{"https://blog.example.com/airport", "https://www.example.com/rail", "https://www.example.com/wiki/Air_pressure"}
	if strings.Join(urls, " ") != strings.Join(want, " ") {
		t.Fatalf("links = %q, want %q", urls, want)
	}
	// Without a site, other sites are kept but junk still goes.
	if got := normalizeTaskLinks("https://www.example.com/start", links, map[string]bool{}, "rail", linkScope{}, taskCandidateLimit); len(got) != 4 {
		t.Fatalf("links without a site = %#v", got)
	}
}

func TestSiteOf(t *testing.T) {
	for host, want := range map[string]string{
		"en.wikipedia.org": "wikipedia.org",
		"wikipedia.org":    "wikipedia.org",
		"www.bbc.co.uk":    "bbc.co.uk",
		"www.gov.pt":       "www.gov.pt",
		"portal.gov.pt":    "portal.gov.pt",
		"a.b.dr.dk":        "dr.dk",
		"localhost":        "localhost",
	} {
		if got := siteOf(host); got != want {
			t.Errorf("siteOf(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestParseMarkdownPageDropsConsentText(t *testing.T) {
	markdown := "# Portugal ranks among most tourism resistant destinations\n\n" +
		"We and our 1087 partners process your personal data, e.g. your IP-number, using technology such as cookies.\n" +
		"The technical storage or access is strictly necessary for the legitimate purpose of enabling a service.\n" +
		"Maximum Storage Duration**: Persistent**Type**: HTML Local Storage and some more words here.\n" +
		"New research has measured resistance to tourism in major European destinations amid rising tensions.\n"
	page := parseMarkdownPage("https://www.theportugalnews.com/news/x", markdown)
	if page.Text != "New research has measured resistance to tourism in major European destinations amid rising tensions." {
		t.Fatalf("text = %q", page.Text)
	}
	if page.Blocked != "" {
		t.Fatalf("article judged blocked: %q", page.Blocked)
	}
}

func TestParseMarkdownPageDetectsStandInPages(t *testing.T) {
	for markdown, want := range map[string]string{
		"# www.railjournal.com\n\nJust a moment...\nVerifying you are human. This may take a few seconds.\n": "a bot challenge",
		"# 404\n\nThe page you were looking for could not be found on this server, sorry about that.\n":      "a missing page",
		"# Access denied\n\nYou do not have permission to access this resource on this server at all.\n":     "an access wall",
	} {
		if got := parseMarkdownPage("https://example.com/x", markdown).Blocked; got != want {
			t.Errorf("Blocked for %q = %q, want %q", markdown, got, want)
		}
	}
}

// fakeExtractor returns facts per page URL, or fails. It follows the links
// listed for a page, or without a list every link it may.
type fakeExtractor struct {
	facts  map[string]string
	follow map[string][]string
	fail   map[string]bool
	seen   *[]ExtractRequest
}

func (x fakeExtractor) Extract(_ context.Context, request ExtractRequest) (Extraction, error) {
	if x.seen != nil {
		*x.seen = append(*x.seen, request)
	}
	if x.fail[request.PageURL] {
		return Extraction{}, errors.New("model unavailable")
	}
	out := Extraction{Facts: x.facts[request.PageURL]}
	for index, link := range request.Links {
		want, listed := x.follow[request.PageURL]
		if len(out.Follow) < request.Follow && (!listed || slices.ContainsFunc(want, func(url string) bool { return strings.HasSuffix(link, " "+url) })) {
			out.Follow = append(out.Follow, index)
		}
	}
	return out, nil
}

func TestExtractTaskPageKeepsFactsPicksLinksAndFallsBackToText(t *testing.T) {
	text := strings.Repeat("Some readable article text about the goal. ", 20) + "Lisbon averaged €6.124/m² in Q1 2026."
	links := []taskLink{{URL: "https://a/1", Label: "One"}, {URL: "https://a/2", Label: "Two"}, {URL: "https://a/3", Label: "Three"}}
	reads := []readTaskPage{
		{page: taskPage{URL: "https://a", Text: text, Data: text}, links: slices.Clone(links)},
		{page: taskPage{URL: "https://b", Text: text, Data: text}},
		{page: taskPage{URL: "https://c", Text: text, Data: text}, links: slices.Clone(links)},
	}
	var seen []ExtractRequest
	extractor := fakeExtractor{
		facts:  map[string]string{"https://a": "- Lisbon: €6,124/m² (Q1 2026)"},
		follow: map[string][]string{"https://a": {"https://a/3", "https://a/1"}},
		fail:   map[string]bool{"https://c": true},
		seen:   &seen,
	}
	tracker := &taskTracker{}
	for i := range reads {
		extractTaskPage(context.Background(), extractor, "prices", "- found before", &reads[i], tracker)
	}
	if reads[0].result == nil || reads[0].result.Facts != "- Lisbon: €6,124/m² (Q1 2026)" || reads[0].result.Text != "" {
		t.Fatalf("page with facts = %#v", reads[0].result)
	}
	if got := reads[0].links; len(got) != 2 || got[0].URL != "https://a/1" || got[1].URL != "https://a/3" || got[0].Score <= got[1].Score {
		t.Fatalf("followed links = %#v, want the picks only, best first", got)
	}
	if seen[0].Found != "- found before" || len(seen[0].Links) != 3 || seen[0].Links[0] != "One — https://a/1" {
		t.Fatalf("extract request = %#v", seen[0])
	}
	if reads[1].result != nil {
		t.Fatalf("page without facts = %#v", reads[1].result)
	}
	if reads[2].result == nil || reads[2].result.Text == "" || len(reads[2].links) != informationFollow {
		t.Fatalf("page whose extraction failed = %#v, links %d", reads[2].result, len(reads[2].links))
	}
	kept := pagesWithFacts([]browserapi.TaskPage{*reads[0].result, *reads[2].result})
	if len(kept) != 2 || kept[0].URL != "https://a" || kept[1].URL != "https://c" {
		t.Fatalf("pagesWithFacts = %#v", kept)
	}
	if trace := strings.Join(tracker.trace, "\n"); !strings.Contains(trace, "nothing for the goal") || !strings.Contains(trace, "pulling out facts failed") ||
		!strings.Contains(trace, "following 2 of its 3 links") {
		t.Fatalf("trace = %s", trace)
	}
}

func TestGoalWordsSkipCommonWords(t *testing.T) {
	if got := strings.Join(goalWords("Extract the facts about prices and any warnings for Crete"), " "); got != "prices warnings crete" {
		t.Fatalf("goalWords = %q", got)
	}
}

// fakeObscura writes an obscura stand-in that prints the markdown file
// named after the last path segment of the URL it is asked to fetch.
func fakeObscura(t *testing.T, pages map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, markdown := range pages {
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(markdown), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Batch mode (--file -) prints a status line, 404 for pages it lacks.
	script := "#!/bin/sh\nif [ \"$2\" = --file ]; then read -r last; else for last; do :; done; fi\n" +
		"name=${last##*/}\ncase \"$name\" in *.*|'') name=index;; esac\n" +
		"if [ \"$2\" = --file ]; then status=404; [ -f \"" + dir + "/$name.md\" ] && status=200; echo \"{\\\"status\\\":$status}\"; exit 0; fi\n" +
		"cat \"" + dir + "/$name.md\" 2>/dev/null || exit 1\n"
	path := filepath.Join(dir, "obscura")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInformationTaskFollowsSiteLinksAndReturnsFacts(t *testing.T) {
	prose := func(topic string) string {
		return strings.Repeat("This paragraph explains "+topic+" in enough words to count as readable text. ", 5) + "\n"
	}
	executable := fakeObscura(t, map[string]string{
		"index": "# Rail\n\n" + prose("the rail plan") +
			"[Lisbon to Porto line](https://www.example.com/porto)\n[Blocked page](https://www.example.com/blocked)\n" +
			"[Share](https://twitter.com/share?url=https://www.example.com/porto)\n[Elsewhere](https://other.org/rail)\n",
		"porto":   "# Porto line\n\n" + prose("the Porto line, which opens in 2030"),
		"blocked": "# Just a moment...\n\nChecking your browser before accessing the site.\n",
	})
	var seen []ExtractRequest
	extractor := fakeExtractor{facts: map[string]string{
		"https://www.example.com/porto": "- Lisbon–Porto opens in 2030",
		"https://www.example.com":       "- The plan has three phases",
	}, follow: map[string][]string{
		"https://www.example.com": {"https://www.example.com/porto", "https://www.example.com/blocked"},
	}, seen: &seen}
	start, _ := url.Parse("https://www.example.com")
	tracker := &taskTracker{}
	result, err := (&Manager{}).runInformationTask(context.Background(), executable, fakeDecider{relevance: 0.8}, extractor, 8, "rail plan Porto", start, tracker)
	if err != nil {
		t.Fatal(err)
	}
	trace := strings.Join(result.Trace, "\n")
	if len(result.Pages) != 2 || result.Pages[0].Facts == "" || result.Pages[1].Facts == "" {
		t.Fatalf("pages = %#v\ntrace:\n%s", result.Pages, trace)
	}
	if !strings.Contains(trace, "Skipped https://www.example.com/blocked: it is a bot challenge") {
		t.Fatalf("blocked page not reported:\n%s", trace)
	}
	if strings.Contains(trace, "twitter.com") || strings.Contains(trace, "other.org") {
		t.Fatalf("followed junk or an unpicked site:\n%s", trace)
	}
	// Other sites are offered, as a page's sources may be there; junk is not.
	offered := strings.Join(seen[0].Links, "\n")
	if !strings.Contains(offered, "https://other.org/rail") || strings.Contains(offered, "twitter.com") {
		t.Fatalf("offered links:\n%s", offered)
	}
}

func TestParseMarkdownPageStartsAtTheMainHeadingAndKeepsFigures(t *testing.T) {
	consent := strings.Repeat("_ga**Used to send data to Google Analytics about the visitor's device and behavior across sites.\n", 2000)
	markdown := "[Home](/)[News](/news)\n" + consent +
		"# Portugal Median Country Speeds\n\n" +
		"Ranking mobile and fixed broadband speeds from around the world on a monthly basis, updated mid-month.\n" +
		"Mobile\nRank\n28\nDownload\n209.01\nMbps\n\n" +
		"Results are updated mid-month for the previous three months, using the Precision Threshold.\n"
	page := parseMarkdownPage("https://www.speedtest.net/global-index/portugal", markdown)
	if strings.Contains(page.Text, "Google Analytics") || strings.Contains(page.Data, "Google Analytics") {
		t.Fatal("consent text before the main heading was kept")
	}
	if !strings.Contains(page.Data, "Mobile Rank 28 Download 209.01 Mbps") {
		t.Fatalf("data = %q, want the figures joined into one line", page.Data)
	}
	if strings.Contains(page.Text, "209.01") {
		t.Fatalf("prose kept the short figure lines: %q", page.Text)
	}
}

func TestNormalizeTaskLinksSkipsTranslations(t *testing.T) {
	links := []taskLink{
		{URL: "/news/2026/tourism", Label: "Tourism"},
		{URL: "/fr/nouvelles/2026/tourism", Label: "Tourisme"},
		{URL: "/ru/ru-news/2026/tourism", Label: "Туризм"},
		{URL: "/se/nyheter/2026/turism", Label: "Turism"},
		{URL: "/br/noticias/2026/turismo", Label: "Turismo"},
		{URL: "/usa/travel", Label: "Travel"},
	}
	got := normalizeTaskLinks("https://www.example.com/news/2026/start", links, map[string]bool{}, "tourism", linkScope{site: "example.com"}, taskCandidateLimit)
	var urls []string
	for _, link := range got {
		urls = append(urls, link.URL)
	}
	if strings.Join(urls, " ") != "https://www.example.com/news/2026/tourism https://www.example.com/usa/travel" {
		t.Fatalf("links = %q", urls)
	}
}

func TestNormalizeTaskLinksResolvesAgainstADirectoryPage(t *testing.T) {
	links := []taskLink{{URL: "rust-2021/index.html", Label: "Rust 2021"}, {URL: "/edition-guide", Label: "This page"}}
	visited := map[string]bool{pageKey("https://doc.example.org/edition-guide/"): true}
	got := normalizeTaskLinks("https://doc.example.org/edition-guide/", links, visited, "rust 2021", linkScope{site: "example.org"}, taskCandidateLimit)
	if len(got) != 1 || got[0].URL != "https://doc.example.org/edition-guide/rust-2021/index.html" {
		t.Fatalf("links = %#v", got)
	}
}

func TestNormalizeTaskLinksWeighsRareGoalWords(t *testing.T) {
	links := []taskLink{
		{URL: "/wiki/Everest_season", Label: "Everest 2018 season summary"},
		{URL: "/wiki/Everest_summiters", Label: "Everest summiters"},
		{URL: "/wiki/South_Summit", Label: "South Summit of Everest"},
		{URL: "/wiki/Summit_records", Label: "Records to the summit"},
		{URL: "/wiki/Everest_deaths", Label: "Deaths on Everest"},
		{URL: "/wiki/Atmospheric_pressure", Label: "Atmospheric pressure"},
	}
	got := normalizeTaskLinks("https://en.example.org/wiki/Mount_Everest", links, map[string]bool{}, "air pressure at the summit of Everest compared to sea level", linkScope{site: "example.org"}, taskCandidateLimit)
	if got[0].URL != "https://en.example.org/wiki/Atmospheric_pressure" || got[len(got)-1].Score != got[len(got)-2].Score {
		t.Fatalf("links = %#v", got)
	}
}

func TestParseMarkdownPageKeepsParenthesesInLinks(t *testing.T) {
	page := parseMarkdownPage("https://en.example.org/wiki/Everest", "# Everest\n\nSee [South Summit](https://en.example.org/wiki/South_Summit_(Mount_Everest)) and [base](/wiki/Base \"title\").\n")
	if len(page.Links) != 2 || page.Links[0].URL != "https://en.example.org/wiki/South_Summit_(Mount_Everest)" || page.Links[1].URL != "/wiki/Base" {
		t.Fatalf("links = %#v", page.Links)
	}
}

func TestObscuraPageRendersAPageWithoutScriptsWhenRenderingFails(t *testing.T) {
	dir := t.TempDir()
	// Rendering the live URL fails; the served HTML has a script, and the
	// local copy rendered from it must not.
	script := "#!/bin/sh\nfor last; do :; done\n" +
		"case \"$*\" in *original*) echo '<!doctype html><title>Tower</title><script>while(1){}</script><p>The tower is 330 m tall.</p>'; exit 0;; esac\n" +
		"case \"$last\" in file://*) path=${last#file://}; grep -q '<script' \"$path\" && exit 1; printf '# Tower\\n\\nThe tower is 330 m tall, which made it the tallest structure in the world for decades.\\n'; exit 0;; esac\n" +
		"exit 1\n"
	executable := filepath.Join(dir, "obscura")
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	page, err := obscuraPage(context.Background(), executable, t.TempDir(), "https://en.example.org/wiki/Tower")
	if err != nil || page.URL != "https://en.example.org/wiki/Tower" || !strings.Contains(page.Text, "330 m") {
		t.Fatalf("page = %#v, %v", page, err)
	}
}

func TestGroundedFactsDropsFiguresFromElsewhereAndEmptyHeadings(t *testing.T) {
	text := "Chania averages €3.102 per m² in Q2 2026, up 6,9% on the year. Notary fees are 0.8% up to €120,000 and 0.7% to €380,000."
	facts := strings.Join([]string{
		"**Prices**",
		"- Chania: €3,102/m² (Q2 2026), up 6.9%",
		"- Notary: 0.8% to €120,000; 0.7% from €120,001 to €380,000",
		"- Supplementary tax above €250,000",
		"**Short-let fee (TAKK/€100 per night)**",
		"**Risks**",
		"- Title checks matter",
	}, "\n")
	got, dropped := groundedFacts(facts, text)
	want := "**Prices**\n- Chania: €3,102/m² (Q2 2026), up 6.9%\n- Notary: 0.8% to €120,000; 0.7% from €120,001 to €380,000\n**Risks**\n- Title checks matter"
	if got != want || dropped != 1 {
		t.Fatalf("groundedFacts() = %q, %d", got, dropped)
	}
	if got, dropped := groundedFacts("**Prices**\n- Supplementary tax above €250,000", text); got != "" || dropped != 1 {
		t.Fatalf("groundedFacts() with nothing grounded = %q, %d", got, dropped)
	}
}

func TestObscuraPageUsesAScriptFreeArticleWhileTheFullRenderIsSlow(t *testing.T) {
	defer func(delay time.Duration) { staticRenderDelay = delay }(staticRenderDelay)
	staticRenderDelay = 10 * time.Millisecond
	dir := t.TempDir()
	article := strings.Repeat("The tower is 330 m tall, which made it the tallest structure in the world for decades. ", 30)
	script := "#!/bin/sh\nfor last; do :; done\n" +
		"case \"$*\" in *original*) echo '<!doctype html><html><head><title>Tower</title></head><body><script>while(1){}</script><p>text</p></body></html>'; exit 0;; esac\n" +
		"case \"$last\" in file://*) grep -q '<base href=\"https://en.example.org/wiki/Tower\">' \"${last#file://}\" || exit 1; printf '# Tower\\n\\n" + article + "\\n'; exit 0;; esac\n" +
		"sleep 10\n"
	executable := filepath.Join(dir, "obscura")
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	page, err := obscuraPage(context.Background(), executable, t.TempDir(), "https://en.example.org/wiki/Tower")
	if err != nil || !strings.Contains(page.Text, "330 m") || time.Since(started) > 5*time.Second {
		t.Fatalf("page = %#v, %v after %s", page, err, time.Since(started))
	}
}

func TestInformationTaskFollowsBackupLinksWhenThePicksAreDead(t *testing.T) {
	prose := strings.Repeat("This paragraph explains the summit air pressure in enough words to count as readable text. ", 5) + "\n"
	executable := fakeObscura(t, map[string]string{
		"index": "# Everest\n\n" + prose +
			"[Summit air pressure calculator](https://www.example.com/dead1)\n[Summit air pressure archive](https://www.example.com/dead2)\n" +
			"[Summit air pressure copy](https://www.example.com/dead3)\n[Atmospheric pressure](https://www.example.com/pressure)\n[Unpicked](https://www.example.com/other)\n",
		"pressure": "# Pressure\n\n" + prose + "At the summit the pressure is about 34 kPa.\n",
	})
	extractor := fakeExtractor{facts: map[string]string{
		"https://www.example.com":          "- The threat is low pressure",
		"https://www.example.com/pressure": "- Summit pressure is about 34 kPa",
	}, follow: map[string][]string{
		"https://www.example.com": {"https://www.example.com/dead1", "https://www.example.com/dead2", "https://www.example.com/dead3", "https://www.example.com/pressure"},
	}}
	start, _ := url.Parse("https://www.example.com")
	result, err := (&Manager{}).runInformationTask(context.Background(), executable, nil, extractor, 8, "summit air pressure", start, &taskTracker{})
	trace := strings.Join(result.Trace, "\n")
	if err != nil || len(result.Pages) != 2 || result.Pages[1].Facts != "- Summit pressure is about 34 kPa" {
		t.Fatalf("pages = %#v, %v\ntrace:\n%s", result.Pages, err, trace)
	}
	if strings.Index(trace, "Could not read https://www.example.com/dead3") > strings.Index(trace, "Read https://www.example.com/pressure") ||
		strings.Contains(trace, "example.com/other") {
		t.Fatalf("backup read before the picks failed, or an unpicked link read:\n%s", trace)
	}
}

func TestInformationTaskReportsAStartPageThatDoesNotExist(t *testing.T) {
	executable := fakeObscura(t, map[string]string{"index": "# Home\n\n" + strings.Repeat("Readable text about other things entirely. ", 10)})
	start, _ := url.Parse("https://www.example.com/news/guessed-article")
	result, err := (&Manager{}).runInformationTask(context.Background(), executable, fakeDecider{relevance: 0.8}, fakeExtractor{}, 8, "rail plan", start, &taskTracker{})
	if err != nil || result.Status != "completed" || len(result.Trace) != 1 || !strings.Contains(result.Trace[0], "it is a missing page (HTTP 404)") {
		t.Fatalf("result = %#v, %v", result, err)
	}
}

func TestInformationTaskReportsAMissingStartPageButHandsOffAWall(t *testing.T) {
	start, _ := url.Parse("https://www.example.com")
	run := func(markdown string) (browserapi.TaskResult, error) {
		executable := fakeObscura(t, map[string]string{"index": markdown})
		return (&Manager{}).runInformationTask(context.Background(), executable, fakeDecider{relevance: 0.8}, fakeExtractor{}, 8, "rail plan", start, &taskTracker{})
	}
	result, err := run("# 404\n\nThe page you were looking for could not be found on this server, sorry about that.\n")
	if err != nil || result.Status != "completed" || !strings.Contains(strings.Join(result.Trace, "\n"), "it is a missing page") {
		t.Fatalf("missing start page: %#v, %v", result, err)
	}
	if _, err := run("# www.example.com\n\n## Performing security verification\n\nThis website uses a security service to protect against malicious bots.\n"); err == nil {
		t.Fatal("a bot challenge did not hand the task to the visible browser")
	}
}

func TestNewFactsDropsBulletsFoundBefore(t *testing.T) {
	seen := map[string]bool{}
	if got := newFacts("- Lisbon: €6,124/m²\n- Porto: €3,900/m²", seen); got != "- Lisbon: €6,124/m²\n- Porto: €3,900/m²" {
		t.Fatalf("first page = %q", got)
	}
	if got := newFacts("**Prices**\n*   Lisbon: €6,124/m².\n- Faro: €4,000/m²", seen); got != "**Prices**\n- Faro: €4,000/m²" {
		t.Fatalf("second page = %q", got)
	}
	if got := newFacts("- **Porto**: €3,900/m²", seen); got != "" {
		t.Fatalf("page with only repeats = %q", got)
	}
}

// A forum that shows a browser it does not support only a notice keeps its
// topic in noscript, which the script-free copy unwraps and renders.
func TestObscuraPageReadsNoscriptContentBehindABrowserNotice(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nfor last; do :; done\n" +
		"case \"$*\" in *original*) echo '<!doctype html><title>Topic</title><script>boot()</script><noscript data-path=\"/t/1\"><h1>Grant a badge</h1><p>Admins can grant a badge to one user from the badge page.</p></noscript>'; exit 0;; esac\n" +
		"case \"$last\" in file://*) path=${last#file://}; grep -q '<noscript' \"$path\" && exit 1; printf '# Grant a badge\\n\\nAdmins can grant a badge to one user from the badge page, choosing the user and an optional reason.\\n'; exit 0;; esac\n" +
		"echo 'Unfortunately, your browser is unsupported.'; exit 0\n"
	executable := filepath.Join(dir, "obscura")
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	page, err := obscuraPage(context.Background(), executable, t.TempDir(), "https://forum.example.org/t/1")
	if err != nil || !strings.Contains(page.Text, "grant a badge to one user") {
		t.Fatalf("page = %#v, %v", page, err)
	}
}

// A short page whose script-free copy holds no more stays as rendered.
func TestObscuraPageKeepsAShortRenderWhenTheCopyIsNoLonger(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nfor last; do :; done\n" +
		"case \"$*\" in *original*) echo '<!doctype html><title>Contact</title><p>Mail us.</p>'; exit 0;; esac\n" +
		"case \"$last\" in file://*) printf 'Mail us.\\n'; exit 0;; esac\n" +
		"printf '# Contact\\n\\nMail us at help@example.org.\\n'; exit 0\n"
	executable := filepath.Join(dir, "obscura")
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	page, err := obscuraPage(context.Background(), executable, t.TempDir(), "https://example.org/contact")
	if err != nil || page.Title != "Contact" || !strings.Contains(page.Data, "help@example.org") {
		t.Fatalf("page = %#v, %v", page, err)
	}
}
