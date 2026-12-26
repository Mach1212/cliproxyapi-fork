package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The resets on a Claude Max account's usage page as Claude answered it, both grants used.
const claudeUsedGrants = `{"eligible":true,"ineligible_reason":null,"at_limit":true,"exhausted":["seven_day"],"grants":[
	{"id":"full-reset-2611","label":"One full limit reset (November 2026)","resets_total":1,"resets_left":0,"starts_at":"2026-11-10T21:30:00+00:00","ends_at":"2026-12-10T22:00:00+00:00","clears":["seven_day","seven_day_overage_included"],"paused":false,"usable_now":false,"use_requires_limit":false,"percent_used":{"seven_day":100,"seven_day_overage_included":4},"blocking":[],"arm":null,"type":"weekly","unavailable_reason":"unavailable","gives_back_weekly":false},
	{"id":"launch-2610-fable","label":"New model launch: one Fable reset for Max, Team Premium and Enterprise Premium","resets_total":1,"resets_left":0,"starts_at":"2026-11-09T18:00:00+00:00","ends_at":"2027-03-09T07:59:00+00:00","clears":["seven_day_overage_included"],"paused":false,"usable_now":false,"use_requires_limit":false,"percent_used":{"seven_day_overage_included":4,"seven_day":100},"blocking":[],"arm":null,"type":"full","unavailable_reason":"unavailable","gives_back_weekly":true}
],"next_grant_id":null,"weekly_resets_at":"2026-12-07T23:00:00+00:00","cooldown_until":null,"paused_held":false}`

// The reset credits of a Codex account as OpenAI listed them, with three more made up.
const codexCredits = `{"credits":[
	{"id":"RateLimitResetCredit_492922db618081919bdebddd1b8358ba","reset_type":"codex_rate_limits","is_supported_by_plan":true,"status":"available","granted_at":"2026-11-26T05:54:49.445086Z","expires_at":"2026-12-26T05:54:49.445086Z","redeem_started_at":null,"redeemed_at":null,"title":"Full reset","description":"Thanks for using Codex! You've been granted one free rate limit reset."},
	{"id":"RateLimitResetCredit_1ed105450b7081919d163645194c4329","reset_type":"codex_rate_limits","is_supported_by_plan":true,"status":"available","granted_at":"2026-11-12T22:26:40.647269Z","expires_at":"2026-12-12T22:26:40.647269Z","redeem_started_at":null,"redeemed_at":null,"title":"Full reset","description":"Thanks for using Codex! You've been granted one free rate limit reset."},
	{"id":"RateLimitResetCredit_used","reset_type":"codex_rate_limits","status":"redeemed","expires_at":"2026-12-20T00:00:00Z","title":"Full reset"},
	{"id":"RateLimitResetCredit_other_plan","reset_type":"codex_rate_limits","is_supported_by_plan":false,"status":"available","title":"Full reset"}
],"available_count":2,"total_earned_count":0,"immediate_reset_purchase_eligible":false,"history_enabled":true}`

const (
	claudeOrganization = "8b8f2b3c-1d2e-4f5a-8b6c-7d8e9f0a1b2c"
	claimURL           = "https://api.anthropic.com/api/organizations/" + claudeOrganization + "/reset_rate_limits"
	consumeURL         = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
)

var requestIDShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// described puts resets in words a test compares.
func described(resets []reset) []string {
	out := []string{}
	for _, r := range resets {
		expires := "never"
		if !r.expires.IsZero() {
			expires = r.expires.UTC().Format(time.RFC3339Nano)
		}
		out = append(out, fmt.Sprintf("%s %s %q left=%d expires=%s usable=%v waits=%q", r.id, r.kind, r.name, r.left, expires, r.usable, r.waitsFor))
	}
	return out
}

func claudePage(utilization float64, cedar string) string {
	return fmt.Sprintf(`{"seven_day":{"utilization":%v,"resets_at":%q},"limits":[],"cedar_ember":%s}`, utilization, testNow.Add(5*time.Hour).Format(time.RFC3339), cedar)
}

func codexPage(used int, reached bool, applicable int) string {
	return fmt.Sprintf(`{"rate_limit":{"allowed":true,"limit_reached":%v,"primary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_at":%d}},"rate_limit_reset_credits":{"available_count":2,"applicable_available_count":%d}}`, reached, used, testNow.Add(48*time.Hour).Unix(), applicable)
}

const weeklyGrant = `{"eligible":true,"grants":[{"id":"weekly-1","resets_left":1,"ends_at":"2026-12-10T22:00:00+00:00","usable_now":true,"clears":["seven_day"],"type":"weekly"}]}`

// heldBack is an account of the provider that the proxy holds back until its week starts over in
// five hours: its last answer said the week is used up.
func heldBack(id, provider string) *coreauth.Auth {
	auth := &coreauth.Auth{ID: id, Provider: provider, Status: coreauth.StatusError, Unavailable: true, NextRetryAfter: testNow.Add(5 * time.Hour)}
	auth.Quota = coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: testNow.Add(5 * time.Hour)}
	auth.LastError = &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	auth.Quota.Signals = map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "1.0",
		"Anthropic-Ratelimit-Unified-7d-Reset":       fmt.Sprint(testNow.Add(5 * time.Hour).Unix()),
	}
	switch provider {
	case "claude":
		auth.Metadata = map[string]any{"organization_uuid": claudeOrganization}
	case "codex":
		auth.Metadata = map[string]any{"account_id": "acct-1"}
	}
	return auth
}

func register(t *testing.T, p *Pool, auths ...*coreauth.Auth) {
	t.Helper()
	for _, auth := range auths {
		if _, err := p.manager.Register(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
	}
}

func siteCall(t *testing.T, p *Pool, method, path, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+siteKey)
	w := httptest.NewRecorder()
	p.apiHandler().ServeHTTP(w, r)
	var decoded map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &decoded)
	return w.Code, decoded
}

func askedFor(pages *usagePages, url string) []map[string]any {
	pages.mu.Lock()
	defer pages.mu.Unlock()
	var calls []map[string]any
	for _, call := range pages.asked {
		if call["url"] == url {
			calls = append(calls, call)
		}
	}
	return calls
}

func dataOf(t *testing.T, call map[string]any) map[string]string {
	t.Helper()
	var data map[string]string
	if err := json.Unmarshal([]byte(call["data"].(string)), &data); err != nil {
		t.Fatalf("the request's body: %v", err)
	}
	return data
}

func TestClaudeResetsAreTheGrantsOnItsUsagePage(t *testing.T) {
	read := func(cedar string) []reset {
		t.Helper()
		page, err := readClaudeUsage([]byte(claudePage(100, cedar)))
		if err != nil {
			t.Fatal(err)
		}
		if !page.resetsKnown {
			t.Errorf("%s: the page says what resets there are", cedar)
		}
		return page.resets
	}
	for _, cedar := range []string{claudeUsedGrants, `{"eligible":false,"ineligible_reason":"no_grant","grants":[]}`, `{"eligible":false,"grants":[{"id":"g","resets_left":1,"usable_now":true}]}`} {
		if got := read(cedar); len(got) != 0 {
			t.Errorf("%s: %v", cedar, described(got))
		}
	}
	got := read(`{"eligible":true,"grants":[
		{"id":"weekly-1","resets_left":2,"ends_at":"2026-12-10T22:00:00+00:00","usable_now":true,"clears":["seven_day"],"type":"weekly","gives_back_weekly":false},
		{"id":"fable-1","resets_left":1,"ends_at":null,"usable_now":false,"clears":["seven_day_overage_included"],"type":"full","gives_back_weekly":true},
		{"id":"session-1","resets_left":1,"clears":["five_hour"],"usable_now":true},
		{"id":"both-1","resets_left":1,"clears":["five_hour","seven_day"],"usable_now":true},
		{"id":"weekly-2","resets_left":1,"clears":["seven_day"],"type":{"a":"shape the pool does not know"},"usable_now":true},
		{"id":"paused","resets_left":1,"paused":true,"usable_now":true,"type":"weekly"},
		{"id":"bad-end","resets_left":1,"ends_at":"soon","type":"weekly"},
		{"id":"odd-left","resets_left":"one","type":"weekly"},
		{"id":"not an id","resets_left":1,"type":"weekly"}
	]}`)
	want := []string{
		`weekly-1 weekly "Weekly reset" left=2 expires=2026-12-10T22:00:00Z usable=true waits="week"`,
		`fable-1 fable "Fable reset" left=1 expires=never usable=false waits="Fable"`,
		`session-1 session "5-hour reset" left=1 expires=never usable=true waits=""`,
		`both-1 full "Full reset" left=1 expires=never usable=true waits="week"`,
		`weekly-2 weekly "Weekly reset" left=1 expires=never usable=true waits="week"`,
	}
	if strings.Join(described(got), "\n") != strings.Join(want, "\n") {
		t.Errorf("resets:\n%s", strings.Join(described(got), "\n"))
	}

	// Of two grants of a kind, the one Claude names as next goes before the one that expires
	// first, and one Claude takes now before both.
	page, err := readClaudeUsage([]byte(claudePage(100, `{"eligible":true,"next_grant_id":"later","grants":[
		{"id":"sooner","resets_left":1,"ends_at":"2026-12-01T00:00:00Z","usable_now":true,"type":"weekly"},
		{"id":"later","resets_left":1,"ends_at":"2026-12-20T00:00:00Z","usable_now":true,"type":"weekly"},
		{"id":"waiting","resets_left":1,"ends_at":"2026-11-20T00:00:00Z","usable_now":false,"type":"weekly"}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	if chosen, _ := chooseReset(page.resets, "weekly"); chosen.id != "later" {
		t.Errorf("chose %s; want Claude's next grant", chosen.id)
	}

	// The site gets one offer per kind.
	encoded, _ := json.Marshal(offers(got))
	wantOffers := `[{"kind":"weekly","name":"Weekly reset","count":3,"expires_at":"2026-12-10T22:00:00Z","usable_now":true,"waits_for":"week"},` +
		`{"kind":"fable","name":"Fable reset","count":1,"expires_at":null,"usable_now":false,"waits_for":"Fable"},` +
		`{"kind":"session","name":"5-hour reset","count":1,"expires_at":null,"usable_now":true},` +
		`{"kind":"full","name":"Full reset","count":1,"expires_at":null,"usable_now":true,"waits_for":"week"}]`
	if string(encoded) != wantOffers {
		t.Errorf("offers: %s", encoded)
	}
}

func TestClaudesPageIsAskedForTheResets(t *testing.T) {
	p := newTestPool(t, account{id: "max.json", provider: "claude"})
	pages := serveUsagePages(t, p)
	const plain = "https://api.anthropic.com/api/oauth/usage"
	pages.pages[plain] = claudePage(40, `null`)
	pages.pages[plain+"?cedar_ember=1"] = claudePage(40, weeklyGrant)
	p.readUsagePages(context.Background())
	want := `weekly-1 weekly "Weekly reset" left=1 expires=2026-12-10T22:00:00Z usable=true waits="week"`
	if got := described(p.probes.resetsOf("max.json", testNow)); len(got) != 1 || got[0] != want {
		t.Fatalf("resets: %v", got)
	}

	// A page that does not say what resets there are leaves the ones read before.
	now := testNow
	p.now = func() time.Time { return now }
	for _, cedar := range []string{`null`, `"something new"`} {
		pages.pages[plain+"?cedar_ember=1"] = claudePage(50, cedar)
		now = now.Add(probeWait)
		p.readUsagePages(context.Background())
		if week, _ := p.probes.get("max.json", now); week.Used != .5 {
			t.Errorf("%s: the page was not read: %+v", cedar, week)
		}
		if got := described(p.probes.resetsOf("max.json", now)); len(got) != 1 || got[0] != want {
			t.Errorf("%s: resets: %v", cedar, got)
		}
	}
}

func TestCodexResetsAreItsAvailableCredits(t *testing.T) {
	page, err := readCodexUsage([]byte(`{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":81,"limit_window_seconds":604800,"reset_after_seconds":226587,"reset_at":1796887805},"secondary_window":null},"rate_limit_reset_credits":{"available_count":2,"applicable_available_count":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	resets, err := readCodexResets([]byte(codexCredits), page)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`RateLimitResetCredit_492922db618081919bdebddd1b8358ba codex_rate_limits "Full reset" left=1 expires=2026-12-26T05:54:49.445086Z usable=false waits="week"`,
		`RateLimitResetCredit_1ed105450b7081919d163645194c4329 codex_rate_limits "Full reset" left=1 expires=2026-12-12T22:26:40.647269Z usable=false waits="week"`,
	}
	if strings.Join(described(resets), "\n") != strings.Join(want, "\n") {
		t.Errorf("credits while the week is not used up:\n%s", strings.Join(described(resets), "\n"))
	}
	if chosen, _ := chooseReset(resets, "codex_rate_limits"); chosen.id != "RateLimitResetCredit_1ed105450b7081919d163645194c4329" {
		t.Errorf("the credit used first is not the one that expires first: %s", chosen.id)
	}

	page.resetsApplicable = 1
	resets, err = readCodexResets([]byte(`{"credits":[{"id":"untitled","reset_type":"codex_other_limits","status":"available","expires_at":null}]}`), page)
	if err != nil {
		t.Fatal(err)
	}
	if got := described(resets); len(got) != 1 || got[0] != `untitled codex_other_limits "Reset" left=1 expires=never usable=true waits=""` {
		t.Errorf("a credit of another kind: %v", got)
	}
	for _, body := range []string{`{}`, `{"credits":{}}`, `{`} {
		if _, err := readCodexResets([]byte(body), page); err == nil {
			t.Errorf("%s was read as a list of credits", body)
		}
	}
}

func TestUsingAResetGivesTheAccountBackToTheProxy(t *testing.T) {
	p := newTestPool(t)
	register(t, p, heldBack("max.json", "claude"))
	pages := serveUsagePages(t, p)
	usageURL := usageSources["claude"].urls[0]
	pages.pages[usageURL] = claudePage(100, weeklyGrant)
	pages.pages[claimURL] = `{"result":"reset","reason":null,"resets_left":0,"cleared":["seven_day"]}`
	// Once the week is given back, Claude's page says a new one started.
	pages.after = map[string]map[string]string{claimURL: {usageURL: `{"seven_day":{"utilization":0,"resets_at":"2026-11-20T12:00:00Z"},"limits":[],"cedar_ember":{"eligible":true,"grants":[]}}`}}

	auth, _ := p.manager.GetByID("max.json")
	if auth.RecoveryStageAt(testNow) != coreauth.RecoveryStageQuotaBlocked || cooldownOf(auth, testNow) == nil {
		t.Fatalf("the account is not held back to start with")
	}
	status, body := siteCall(t, p, "POST", "/pool/v1/subscriptions/max.json/resets", `{"kind":"weekly"}`)
	if status != http.StatusOK || body["result"] != "reset" {
		t.Fatalf("using the reset: %d %v", status, body)
	}

	claims := askedFor(pages, claimURL)
	if len(claims) != 1 {
		t.Fatalf("claims: %v", claims)
	}
	header := claims[0]["header"].(map[string]any)
	if claims[0]["method"] != "POST" || header["Authorization"] != "Bearer $TOKEN$" || header["anthropic-beta"] != "oauth-2025-04-20" || header["User-Agent"] != "claude-cli/2.1.280 (external, cli)" || header["Content-Type"] != "application/json" {
		t.Errorf("the claim: %v", claims[0])
	}
	if data := dataOf(t, claims[0]); data["program"] != "cedar_ember" || data["grant_id"] != "weekly-1" || !requestIDShape.MatchString(data["request_id"]) {
		t.Errorf("the claim's body: %v", data)
	}
	if reads := askedFor(pages, usageURL); len(reads) != 2 {
		t.Errorf("the page was read %d times; want once before and once after", len(reads))
	}

	auth, _ = p.manager.GetByID("max.json")
	if auth.RecoveryStageAt(testNow) == coreauth.RecoveryStageQuotaBlocked || cooldownOf(auth, testNow) != nil {
		t.Errorf("the proxy still holds the account back")
	}
	// Its last answer said the week is used up, but that was before the week was given back.
	if week := p.weeklyOf(auth, testNow); week.Used != 0 || !week.UsedKnown || !week.ResetAt.Equal(time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("the week after the reset: %+v", week)
	}
	if offers := offers(p.probes.resetsOf("max.json", testNow)); len(offers) != 0 {
		t.Errorf("the used reset is still offered: %+v", offers)
	}
}

func TestAResetThatMayHaveBeenUsedIsAskedForWithTheSameRequestID(t *testing.T) {
	p := newTestPool(t)
	register(t, p, heldBack("max.json", "claude"))
	pages := serveUsagePages(t, p)
	pages.pages[usageSources["claude"].urls[0]] = claudePage(100, weeklyGrant)
	use := func() (int, map[string]any) {
		t.Helper()
		return siteCall(t, p, "POST", "/pool/v1/subscriptions/max.json/resets", `{"kind":"weekly"}`)
	}
	requestIDs := func() []string {
		var ids []string
		for _, call := range askedFor(pages, claimURL) {
			ids = append(ids, dataOf(t, call)["request_id"])
		}
		return ids
	}

	pages.pages[claimURL] = `{"result":"unavailable"}`
	if status, body := use(); status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body["error"]), "could not confirm") {
		t.Fatalf("an answer that does not settle it: %d %v", status, body)
	}
	pages.statuses[claimURL] = http.StatusBadGateway
	if status, _ := use(); status != http.StatusBadRequest {
		t.Fatalf("an answer from Claude that is not one: %d", status)
	}
	delete(pages.statuses, claimURL)
	pages.pages[claimURL] = `{"result":"reset"}`
	if status, body := use(); status != http.StatusOK || body["result"] != "reset" {
		t.Fatalf("asking again: %d %v", status, body)
	}
	if status, body := use(); status != http.StatusOK {
		t.Fatalf("the next use: %d %v", status, body)
	}
	ids := requestIDs()
	if len(ids) != 4 || ids[0] != ids[1] || ids[1] != ids[2] || ids[3] == ids[0] {
		t.Errorf("request ids: %v; want the same until one settled, then a new one", ids)
	}
}

func TestWhatBecameOfAResetIsWhatTheOwnerIsTold(t *testing.T) {
	for _, test := range []struct {
		name, provider, answer string
		status                 int
		wantStatus             int
		want                   string
	}{
		{"claude reset", "claude", `{"result":"reset"}`, 200, 200, "reset"},
		{"claude used by a claim whose answer was lost", "claude", `{"result":"already_used"}`, 200, 200, "reset"},
		{"claude nothing used up", "claude", `{"result":"not_limited"}`, 200, 200, "nothing_to_reset"},
		{"claude not that grant", "claude", `{"result":"ineligible","reason":"not_next_grant"}`, 200, 400, "(not_next_grant)"},
		{"claude resets cooling down", "claude", `{"result":"cooldown"}`, 200, 400, "does not take another reset yet"},
		{"claude login not taken", "claude", `{"error":"invalid token"}`, 401, 400, "Sign it in again"},
		{"claude rate limits resets", "claude", ``, 429, 400, "turning resets away"},
		{"codex reset", "codex", `{"code":"reset","windows_reset":2}`, 200, 200, "reset"},
		{"codex used by a claim whose answer was lost", "codex", `{"code":"already_redeemed","windows_reset":0}`, 200, 200, "reset"},
		{"codex nothing used up", "codex", `{"code":"nothing_to_reset","windows_reset":0}`, 200, 200, "nothing_to_reset"},
		{"codex none left", "codex", `{"code":"no_credit"}`, 200, 400, "no such reset left"},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newTestPool(t)
			register(t, p, heldBack("sub", test.provider))
			pages := serveUsagePages(t, p)
			kind, redeemURL := "weekly", claimURL
			if test.provider == "codex" {
				kind, redeemURL = "codex_rate_limits", consumeURL
				pages.pages[usageSources["codex"].urls[0]] = codexPage(100, true, 1)
				pages.pages[usageSources["codex"].resets] = codexCredits
			} else {
				pages.pages[usageSources["claude"].urls[0]] = claudePage(100, weeklyGrant)
			}
			pages.pages[redeemURL], pages.statuses[redeemURL] = test.answer, test.status
			status, body := siteCall(t, p, "POST", "/pool/v1/subscriptions/sub/resets", fmt.Sprintf(`{"kind":%q}`, kind))
			got := fmt.Sprint(body["result"])
			if status != http.StatusOK {
				got = fmt.Sprint(body["error"])
			}
			if status != test.wantStatus || !strings.Contains(got, test.want) {
				t.Errorf("%d %v", status, body)
			}
			auth, _ := p.manager.GetByID("sub")
			if cleared := cooldownOf(auth, testNow) == nil; cleared != (test.want == "reset") {
				t.Errorf("the cooldown was cleared: %v", cleared)
			}
		})
	}
}

func TestAResetIsUsedOnlyWhenTheProviderTakesIt(t *testing.T) {
	p := newTestPool(t, account{id: "grok", provider: "xai"})
	register(t, p, heldBack("codex", "codex"))
	pages := serveUsagePages(t, p)
	pages.pages[usageSources["codex"].urls[0]] = codexPage(80, false, 0)
	pages.pages[usageSources["codex"].resets] = codexCredits

	for _, test := range []struct{ name, path, body, want string }{
		{"a credit OpenAI does not take yet", "/pool/v1/subscriptions/codex/resets", `{"kind":"codex_rate_limits"}`, "only once its limit is used up"},
		{"a kind the account has none of", "/pool/v1/subscriptions/codex/resets", `{"kind":"weekly"}`, "no such reset left"},
		{"a provider without resets", "/pool/v1/subscriptions/grok/resets", `{"kind":"weekly"}`, "has no resets"},
		{"a field the call does not take", "/pool/v1/subscriptions/codex/resets", `{"kind":"codex_rate_limits","now":true}`, "not the JSON this call takes"},
	} {
		if status, body := siteCall(t, p, "POST", test.path, test.body); status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body["error"]), test.want) {
			t.Errorf("%s: %d %v", test.name, status, body)
		}
	}
	if status, _ := siteCall(t, p, "POST", "/pool/v1/subscriptions/nope/resets", `{"kind":"weekly"}`); status != http.StatusNotFound {
		t.Errorf("an account that does not exist: %d", status)
	}
	p.resets.begin("codex")
	if status, body := siteCall(t, p, "POST", "/pool/v1/subscriptions/codex/resets", `{"kind":"codex_rate_limits"}`); status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body["error"]), "being used") {
		t.Errorf("while another use goes on: %d %v", status, body)
	}
	p.resets.end("codex")
	if consumed := askedFor(pages, consumeURL); len(consumed) != 0 {
		t.Errorf("OpenAI was asked to use a credit: %v", consumed)
	}
}

func TestTheCooldownSaysWhatTheProxyHoldsBack(t *testing.T) {
	whole := heldBack("whole", "claude")
	if got := cooldownOf(whole, testNow); got == nil || !got.Until.Equal(testNow.Add(5*time.Hour)) || got.Models != nil {
		t.Errorf("the whole account: %+v", got)
	}
	// A full Fable limit holds back only the Fable models.
	fable := &coreauth.Auth{ID: "fable", Provider: "claude", Status: coreauth.StatusActive, ModelStates: map[string]*coreauth.ModelState{
		"claude-fable-5-2": {Status: coreauth.StatusError, Unavailable: true, NextRetryAfter: testNow.Add(3 * time.Hour),
			Quota: coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: testNow.Add(3 * time.Hour)}},
		"claude-sonnet-5-5": {Status: coreauth.StatusActive},
	}}
	if got := cooldownOf(fable, testNow); got == nil || !got.Until.Equal(testNow.Add(3*time.Hour)) || strings.Join(got.Models, ",") != "claude-fable-5-2" {
		t.Errorf("the Fable models: %+v", got)
	}
	if got := cooldownOf(&coreauth.Auth{ID: "free", Provider: "claude", Status: coreauth.StatusActive}, testNow); got != nil {
		t.Errorf("an account the proxy does not hold back: %+v", got)
	}
}

func TestClearingTheCooldownLetsTheProxyTryTheAccountAgain(t *testing.T) {
	p := newTestPool(t)
	register(t, p, heldBack("max.json", "claude"))
	if status, body := siteCall(t, p, "DELETE", "/pool/v1/subscriptions/max.json/cooldown", ""); status != http.StatusOK {
		t.Fatalf("clearing: %d %v", status, body)
	}
	auth, _ := p.manager.GetByID("max.json")
	if auth.RecoveryStageAt(testNow) == coreauth.RecoveryStageQuotaBlocked || cooldownOf(auth, testNow) != nil {
		t.Errorf("the proxy still holds the account back")
	}
	// What its last answer said of the week is of before.
	if week := p.weeklyOf(auth, testNow); week.UsedKnown {
		t.Errorf("the week of before: %+v", week)
	}
	if status, _ := siteCall(t, p, "DELETE", "/pool/v1/subscriptions/nope/cooldown", ""); status != http.StatusNotFound {
		t.Errorf("an account that does not exist: %d", status)
	}
}

func TestAResetIsScheduledOnlyForALimitItCanWaitFor(t *testing.T) {
	p := newTestPool(t, account{id: "grok", provider: "xai"})
	register(t, p, heldBack("max.json", "claude"))
	pages := serveUsagePages(t, p)
	pages.pages[usageSources["claude"].urls[0]] = claudePage(50, `{"eligible":true,"grants":[
		{"id":"weekly-1","resets_left":1,"usable_now":true,"type":"weekly"},
		{"id":"session-1","resets_left":1,"usable_now":true,"type":"session"}]}`)
	p.readUsagePages(context.Background())

	for _, test := range []struct{ body, want string }{
		{`{"kind":"session"}`, "5-hour reset cannot wait for a limit"},
		{`{"kind":"monthly"}`, "no such reset"},
	} {
		if status, body := siteCall(t, p, "PUT", "/pool/v1/subscriptions/max.json/scheduled-reset", test.body); status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body["error"]), test.want) {
			t.Errorf("%s: %d %v", test.body, status, body)
		}
	}
	status, body := siteCall(t, p, "PUT", "/pool/v1/subscriptions/max.json/scheduled-reset", `{"kind":"weekly"}`)
	if status != http.StatusOK || body["kind"] != "weekly" || body["name"] != "Weekly reset" || body["waits_for"] != limitWeek || body["since"] != "2026-11-13T12:00:00Z" {
		t.Fatalf("scheduling: %d %v", status, body)
	}

	_, body = siteCall(t, p, "GET", "/pool/v1/subscriptions", "")
	subs := body["subscriptions"].([]any)
	grok, claude := subs[0].(map[string]any), subs[1].(map[string]any)
	if resets, ok := grok["resets"].([]any); !ok || len(resets) != 0 || grok["scheduled_reset"] != nil || grok["cooldown"] != nil {
		t.Errorf("an account without resets: %v", grok)
	}
	if cooldown, _ := claude["cooldown"].(map[string]any); cooldown["until"] != "2026-11-13T17:00:00Z" || cooldown["models"] != nil || len(claude["resets"].([]any)) != 2 || claude["scheduled_reset"].(map[string]any)["kind"] != "weekly" {
		t.Errorf("the account with a scheduled reset: %v", claude)
	}

	if status, _ := siteCall(t, p, "DELETE", "/pool/v1/subscriptions/max.json/scheduled-reset", ""); status != http.StatusOK {
		t.Errorf("unscheduling: %d", status)
	}
	if _, ok := p.state.scheduledReset("max.json"); ok {
		t.Errorf("the reset is still scheduled")
	}
	// A subscription that is removed takes its scheduled reset with it.
	if err := p.state.scheduleReset("max.json", ScheduledReset{Kind: "weekly"}); err != nil {
		t.Fatal(err)
	}
	if err := p.state.removeSubscription("max.json"); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.state.scheduledReset("max.json"); ok {
		t.Errorf("the removed subscription's reset is still scheduled")
	}
}

func TestAScheduledResetIsUsedOnceItsLimitIsUsedUp(t *testing.T) {
	ctx := context.Background()
	p := newTestPool(t)
	register(t, p, &coreauth.Auth{ID: "codex", Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"account_id": "acct-1"}})
	pages := serveUsagePages(t, p)
	usageURL, creditsURL := usageSources["codex"].urls[0], usageSources["codex"].resets
	pages.pages[usageURL], pages.pages[creditsURL] = codexPage(80, false, 0), codexCredits
	p.readUsagePages(ctx)
	if status, body := siteCall(t, p, "PUT", "/pool/v1/subscriptions/codex/scheduled-reset", `{"kind":"codex_rate_limits"}`); status != http.StatusOK {
		t.Fatalf("scheduling: %d %v", status, body)
	}
	watch := func() int {
		t.Helper()
		p.watchScheduledResets(ctx)
		p.background.Wait()
		pages.mu.Lock()
		defer pages.mu.Unlock()
		return len(pages.asked)
	}

	asked := len(pages.asked)
	if watch() != asked {
		t.Fatalf("the provider was asked while the week was not used up")
	}

	pages.pages[usageURL] = codexPage(100, true, 1)
	pages.pages[consumeURL] = `{"code":"reset","windows_reset":2}`
	pages.after = map[string]map[string]string{consumeURL: {usageURL: codexPage(0, false, 0)}}
	p.now = func() time.Time { return testNow.Add(probeWait) }
	p.readUsagePages(ctx)
	watch()
	consumed := askedFor(pages, consumeURL)
	if len(consumed) != 1 {
		t.Fatalf("consumed: %v", consumed)
	}
	if data := dataOf(t, consumed[0]); data["credit_id"] != "RateLimitResetCredit_1ed105450b7081919d163645194c4329" || !requestIDShape.MatchString(data["redeem_request_id"]) {
		t.Errorf("the credit used: %v", data)
	}
	if header := consumed[0]["header"].(map[string]any); header["Chatgpt-Account-Id"] != "acct-1" || header["Authorization"] != "Bearer $TOKEN$" {
		t.Errorf("the consume request: %v", consumed[0])
	}
	if _, ok := p.state.scheduledReset("codex"); ok {
		t.Errorf("the used reset is still scheduled")
	}
	asked = watch()
	if watch() != asked {
		t.Errorf("the provider was asked again once the reset was used")
	}
}

func TestAScheduledResetIsForgottenOnceItsResetIsGone(t *testing.T) {
	ctx := context.Background()
	usageURL := usageSources["claude"].urls[0]
	expiry := time.Date(2026, 12, 10, 22, 0, 0, 0, time.UTC)
	// The week is far from used up, so the pool never tries the scheduled reset.
	start := func(t *testing.T) (*Pool, *usagePages) {
		t.Helper()
		p := newTestPool(t)
		register(t, p, &coreauth.Auth{ID: "max.json", Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{"organization_uuid": claudeOrganization}})
		pages := serveUsagePages(t, p)
		pages.pages[usageURL] = claudePage(1, weeklyGrant)
		p.readUsagePages(ctx)
		if status, body := siteCall(t, p, "PUT", "/pool/v1/subscriptions/max.json/scheduled-reset", `{"kind":"weekly"}`); status != http.StatusOK {
			t.Fatalf("scheduling: %d %v", status, body)
		}
		return p, pages
	}
	scheduledAt := func(p *Pool, at time.Time) bool {
		p.now = func() time.Time { return at }
		p.watchScheduledResets(ctx)
		p.background.Wait()
		_, ok := p.state.scheduledReset("max.json")
		return ok
	}

	t.Run("expired", func(t *testing.T) {
		p, pages := start(t)
		if !scheduledAt(p, expiry.Add(-time.Second)) {
			t.Fatal("forgotten before the reset expired")
		}
		if scheduledAt(p, expiry) {
			t.Error("still scheduled once the reset expired")
		}
		if claims := askedFor(pages, claimURL); len(claims) != 0 {
			t.Errorf("Claude was asked for the reset: %v", claims)
		}
	})
	t.Run("used in Claude's app", func(t *testing.T) {
		p, pages := start(t)
		pages.pages[usageURL] = claudePage(1, `{"eligible":true,"grants":[
			{"id":"weekly-1","resets_left":0,"type":"weekly"},
			{"id":"session-1","resets_left":1,"usable_now":true,"type":"session"}]}`)
		p.now = func() time.Time { return testNow.Add(probeWait) }
		p.readUsagePages(ctx)
		if scheduledAt(p, testNow.Add(probeWait)) {
			t.Error("still scheduled once only a reset of another kind is left")
		}
	})
	t.Run("used on the site", func(t *testing.T) {
		p, pages := start(t)
		pages.pages[claimURL] = `{"result":"reset"}`
		pages.after = map[string]map[string]string{claimURL: {usageURL: claudePage(0, `{"eligible":true,"grants":[]}`)}}
		if status, body := siteCall(t, p, "POST", "/pool/v1/subscriptions/max.json/resets", `{"kind":"weekly"}`); status != http.StatusOK {
			t.Fatalf("using the reset: %d %v", status, body)
		}
		if _, ok := p.state.scheduledReset("max.json"); ok {
			t.Error("still scheduled when the site asks next")
		}
	})
	t.Run("not known", func(t *testing.T) {
		p, pages := start(t)
		// The pool starts anew: it has the schedule, and no page yet, then one without the resets.
		p.probes = newProbes()
		if !scheduledAt(p, testNow) {
			t.Fatal("forgotten before the pool read what resets there are")
		}
		pages.pages[usageURL] = claudePage(1, `null`)
		p.readUsagePages(ctx)
		if !scheduledAt(p, testNow) {
			t.Error("forgotten though the page does not say what resets there are")
		}
	})
}

func TestAScheduledCodexResetWaitsForOpenAIToSayTheWeekIsUsedUp(t *testing.T) {
	ctx := context.Background()
	p := newTestPool(t)
	register(t, p, &coreauth.Auth{ID: "codex", Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"account_id": "acct-1"}})
	pages := serveUsagePages(t, p)
	usageURL, creditsURL := usageSources["codex"].urls[0], usageSources["codex"].resets
	// OpenAI says 100% while the week still serves a little, as it answered the live account.
	pages.pages[usageURL], pages.pages[creditsURL] = codexPage(100, false, 0), codexCredits
	pages.pages[consumeURL] = `{"code":"reset","windows_reset":1}`
	p.readUsagePages(ctx)
	if status, body := siteCall(t, p, "PUT", "/pool/v1/subscriptions/codex/scheduled-reset", `{"kind":"codex_rate_limits"}`); status != http.StatusOK {
		t.Fatalf("scheduling: %d %v", status, body)
	}
	watchAt := func(at time.Time) {
		t.Helper()
		p.now = func() time.Time { return at }
		p.watchScheduledResets(ctx)
		p.background.Wait()
	}

	reads := len(askedFor(pages, usageURL))
	watchAt(testNow)
	if got := len(askedFor(pages, usageURL)); got != reads+1 {
		t.Fatalf("the page was read %d times; want once more", got-reads)
	}
	if scheduled, _ := p.state.scheduledReset("codex"); len(askedFor(pages, consumeURL)) != 0 || scheduled.Problem != "" {
		t.Fatalf("a week OpenAI does not say is used up was taken for one: %+v", scheduled)
	}

	// The week runs out: OpenAI refuses the proxy, which holds the account back. The watcher
	// looks at once, though it waits two minutes after its last try.
	auth, _ := p.manager.GetByID("codex")
	auth.Status, auth.Unavailable, auth.NextRetryAfter = coreauth.StatusError, true, testNow.Add(48*time.Hour)
	auth.Quota = coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: testNow.Add(48 * time.Hour)}
	auth.LastError = &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	if _, err := p.manager.Update(ctx, auth); err != nil {
		t.Fatal(err)
	}
	if held, _ := p.manager.GetByID("codex"); cooldownOf(held, testNow) == nil {
		t.Fatal("the account is not held back")
	}
	pages.pages[usageURL] = codexPage(100, true, 1)
	watchAt(testNow.Add(30 * time.Second))
	if consumed := askedFor(pages, consumeURL); len(consumed) != 1 {
		t.Fatalf("consumed: %v", consumed)
	}
	if _, ok := p.state.scheduledReset("codex"); ok {
		t.Errorf("the used reset is still scheduled")
	}
	if held, _ := p.manager.GetByID("codex"); cooldownOf(held, testNow.Add(30*time.Second)) != nil {
		t.Errorf("the proxy still holds the account back after the reset")
	}
}

func TestTheWatcherTrustsTheAccountsPageReadAgain(t *testing.T) {
	ctx := context.Background()
	p := newTestPool(t)
	// Its last answer says the week is used up, and the proxy holds it back.
	register(t, p, heldBack("max.json", "claude"))
	pages := serveUsagePages(t, p)
	usageURL := usageSources["claude"].urls[0]
	pages.pages[usageURL] = claudePage(40, weeklyGrant)
	p.readUsagePages(ctx)
	if status, body := siteCall(t, p, "PUT", "/pool/v1/subscriptions/max.json/scheduled-reset", `{"kind":"weekly"}`); status != http.StatusOK {
		t.Fatalf("scheduling: %d %v", status, body)
	}
	readsAt := func(at time.Time) int {
		t.Helper()
		p.now = func() time.Time { return at }
		p.watchScheduledResets(ctx)
		p.background.Wait()
		return len(askedFor(pages, usageURL))
	}

	// The page read again says 40%: Claude is not asked, and the watcher waits two minutes,
	// then four.
	reads := readsAt(testNow)
	for _, step := range []struct {
		at   time.Duration
		more int
	}{{time.Minute, 0}, {2 * time.Minute, 1}, {5 * time.Minute, 0}, {6 * time.Minute, 1}} {
		got := readsAt(testNow.Add(step.at))
		if got != reads+step.more {
			t.Errorf("at %s: %d reads; want %d", step.at, got, reads+step.more)
		}
		reads = got
	}
	if claims := askedFor(pages, claimURL); len(claims) != 0 {
		t.Fatalf("Claude was asked while the week was not used up: %v", claims)
	}

	// Now the week is used up, but the grant is not Claude's next one: the pool stops trying.
	pages.pages[usageURL] = claudePage(100, weeklyGrant)
	pages.pages[claimURL] = `{"result":"ineligible","reason":"not_next_grant"}`
	readsAt(testNow.Add(time.Hour))
	scheduled, ok := p.state.scheduledReset("max.json")
	if !ok || !scheduled.GaveUp || !strings.Contains(scheduled.Problem, "not_next_grant") {
		t.Fatalf("after a final refusal: %+v", scheduled)
	}
	reads = readsAt(testNow.Add(2 * time.Hour))
	if readsAt(testNow.Add(3*time.Hour)) != reads || len(askedFor(pages, claimURL)) != 1 {
		t.Errorf("the pool kept trying a reset it gave up on")
	}
	// The scheduled reset and what became of it are kept.
	reloaded, err := loadState(p.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if kept, ok := reloaded.scheduledReset("max.json"); !ok || kept.Kind != "weekly" || !kept.Since.Equal(scheduled.Since) || kept.Problem != scheduled.Problem || !kept.GaveUp {
		t.Errorf("kept: %+v", kept)
	}
}
