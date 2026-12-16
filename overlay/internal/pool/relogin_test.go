package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// login is a login as upstream keeps one, its tokens renewed `ago` before the tests' now.
func login(id, provider string, ago time.Duration, metadata map[string]any) *coreauth.Auth {
	metadata["last_refresh"] = testNow.Add(-ago).Format(time.RFC3339)
	return &coreauth.Auth{ID: id, Provider: provider, Status: coreauth.StatusActive, Metadata: metadata}
}

func codexLogin(id, account, email string, ago time.Duration) *coreauth.Auth {
	return login(id, "codex", ago, map[string]any{"account_id": account, "email": email})
}

func claudeLogin(id, organization, member string, ago time.Duration) *coreauth.Auth {
	return login(id, "claude", ago, map[string]any{"organization_uuid": organization, "account_uuid": member})
}

// removingManagement stands in for the proxy's management API. It takes a login out the way the
// proxy does, leaves every other call to also, and returns the calls made to it.
func removingManagement(t *testing.T, p *Pool, also http.HandlerFunc) *[]string {
	t.Helper()
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/credentials":
			name := r.URL.Query().Get("name")
			if _, ok := p.manager.GetByID(name); !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			p.manager.Remove(r.Context(), name)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case also != nil:
			also(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	p.cfg.ManagementURL, p.cfg.ManagementKeyFile = server.URL, p.cfg.SiteKeyFile
	return &calls
}

func TestAnAccountSignedInAgainUnderAnotherNameKeepsItsRule(t *testing.T) {
	// The proxy names a Codex login after the account's plan: signed in again after the plan
	// changed, the account has a second login, without a rule.
	older := codexLogin("codex-1a2b-ada@example.com-prolite.json", "acct-1", "ada@example.com", 72*time.Hour)
	newer := codexLogin("codex-1a2b-ada@example.com-pro.json", "acct-1", "ada@example.com", time.Hour)
	// Grace's seat of the same workspace has its account_id, and is an account of its own.
	seat := codexLogin("codex-1a2b-grace@example.com-pro.json", "acct-1", "grace@example.com", 100*time.Hour)
	// Two members of one Claude organization, one of them signed in under an older name too.
	claudeOlder := claudeLogin("claude-ada@example.com.json", "org-1", "member-ada", 50*time.Hour)
	claudeNewer := claudeLogin("claude-9f8e-ada@example.com.json", "org-1", "member-ada", 2*time.Hour)
	claudeSeat := claudeLogin("claude-9f8e-grace@example.com.json", "org-1", "member-grace", 3*time.Hour)
	p := newTestPool(t)
	register(t, p, older, newer, seat, claudeOlder, claudeNewer, claudeSeat)
	calls := removingManagement(t, p, nil)
	rule := Rule{Owner: "ada", Share: SharePrivate, BlockFastMode: true}
	scheduled := ScheduledReset{Kind: "codex_rate_limits", Name: "Full reset", WaitsFor: "week", Since: testNow}
	for _, err := range []error{
		p.state.setRule(older.ID, rule),
		p.state.scheduleReset(older.ID, scheduled),
		p.state.setRule(seat.ID, Rule{Owner: "grace"}),
		p.state.setRule(claudeOlder.ID, Rule{Owner: "ada", ReservePercent: 20}),
		p.state.setRule(claudeSeat.ID, Rule{Owner: "grace"}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, usage := siteCall(t, p, http.MethodGet, "/pool/v1/usage", ""); usage["replaced"] != nil {
		t.Errorf("the usage figures name a replaced login before any was replaced: %v", usage["replaced"])
	}

	p.replaceRelogins(context.Background(), "")

	if got := p.state.rule(newer.ID); !reflect.DeepEqual(got, rule) {
		t.Errorf("the newer login's rule: %+v", got)
	}
	if got, ok := p.state.scheduledReset(newer.ID); !ok || !reflect.DeepEqual(got, scheduled) {
		t.Errorf("the newer login's scheduled reset: %+v, %v", got, ok)
	}
	if got := p.state.rule(claudeNewer.ID); got.Owner != "ada" || got.ReservePercent != 20 {
		t.Errorf("the newer Claude login's rule: %+v", got)
	}
	for _, gone := range []string{older.ID, claudeOlder.ID} {
		if _, ok := p.manager.GetByID(gone); ok || p.state.hasRule(gone) {
			t.Errorf("%s is still in the pool", gone)
		}
	}
	for _, kept := range []string{seat.ID, claudeSeat.ID} {
		if _, ok := p.manager.GetByID(kept); !ok || p.state.rule(kept).Owner != "grace" {
			t.Errorf("grace's seat %s was taken for ada's", kept)
		}
	}
	removed := []string{
		"DELETE /credentials?name=" + url.QueryEscape(claudeOlder.ID),
		"DELETE /credentials?name=" + url.QueryEscape(older.ID),
	}
	if got := append([]string(nil), *calls...); len(got) != 2 || !(reflect.DeepEqual(got, removed) || reflect.DeepEqual(got, []string{removed[1], removed[0]})) {
		t.Errorf("calls to the management API:\n%s", strings.Join(got, "\n"))
	}
	// The usage figures keep the login that served them, and name the one that took its place.
	if _, usage := siteCall(t, p, http.MethodGet, "/pool/v1/usage", ""); !reflect.DeepEqual(usage["replaced"], map[string]any{older.ID: newer.ID, claudeOlder.ID: claudeNewer.ID}) {
		t.Errorf("replaced: %v", usage["replaced"])
	}

	// The next look finds nothing to do.
	p.replaceRelogins(context.Background(), "")
	if len(*calls) != 2 {
		t.Errorf("calls to the management API after a second look:\n%s", strings.Join(*calls, "\n"))
	}
}

func TestTheLoginThatTakesAnotherOnesPlaceKeepsItsOwnRule(t *testing.T) {
	older := codexLogin("codex-1a2b-ada@example.com-plus.json", "acct-1", "ada@example.com", 30*24*time.Hour)
	newer := codexLogin("codex-1a2b-ada@example.com-pro.json", "acct-1", "ada@example.com", time.Hour)
	p := newTestPool(t)
	register(t, p, older, newer)
	removingManagement(t, p, nil)
	// The owner set a rule for the newer login before the pool looked.
	own := Rule{Owner: "ada", Share: SharePeople, People: []string{"grace"}}
	if err := p.state.setRule(older.ID, Rule{Owner: "ada", Share: SharePrivate}); err != nil {
		t.Fatal(err)
	}
	if err := p.state.setRule(newer.ID, own); err != nil {
		t.Fatal(err)
	}
	p.replaceRelogins(context.Background(), "")
	if got := p.state.rule(newer.ID); !reflect.DeepEqual(got, own) {
		t.Errorf("the newer login's rule: %+v", got)
	}

	// Signed in once more, under yet another name: the rule goes on, and the usage of every login
	// before is the newest's.
	newest := codexLogin("codex-1a2b-ada@example.com-prolite.json", "acct-1", "ada@example.com", 0)
	register(t, p, newest)
	p.replaceRelogins(context.Background(), "")
	if got := p.state.rule(newest.ID); !reflect.DeepEqual(got, own) {
		t.Errorf("the newest login's rule: %+v", got)
	}
	if got := p.replaced(); !reflect.DeepEqual(got, map[string]string{older.ID: newest.ID, newer.ID: newest.ID}) {
		t.Errorf("replaced: %v", got)
	}
}

func TestASignInOfAnAccountThePoolHasKeepsItsRule(t *testing.T) {
	older := codexLogin("codex-1a2b-ada@example.com-prolite.json", "acct-1", "ada@example.com", 72*time.Hour)
	p := newTestPool(t)
	register(t, p, older)
	rule := Rule{Owner: "ada", Share: SharePrivate, BlockFastMode: true}
	if err := p.state.setRule(older.ID, rule); err != nil {
		t.Fatal(err)
	}
	// The proxy names the Codex login it saved: first under the account's new plan, then, signed
	// in again, under that name once more.
	saved := []string{"codex-1a2b-ada@example.com-pro.json", "codex-1a2b-ada@example.com-pro.json"}
	var started int
	calls := removingManagement(t, p, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/auth-url":
			started++
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "url": "https://auth.openai.com/oauth/authorize", "state": "C" + strconv.Itoa(started)})
		case "/oauth/status":
			id := saved[started-1]
			if _, ok := p.manager.GetByID(id); !ok {
				if _, err := p.manager.Register(r.Context(), codexLogin(id, "acct-1", "ada@example.com", 0)); err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "auth_id": id})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()

	for _, id := range saved {
		start, err := p.startSignin(ctx, "codex", "", Rule{Owner: "grace"})
		if err != nil {
			t.Fatal(err)
		}
		status, err := p.signinStatus(ctx, start.State)
		if err != nil || status.Status != "ok" || status.Subscription != id {
			t.Fatalf("the sign-in: %+v, %v", status, err)
		}
		if got := p.state.rule(id); !reflect.DeepEqual(got, rule) {
			t.Errorf("the rule after a sign-in saved as %s: %+v", id, got)
		}
	}
	if _, ok := p.manager.GetByID(older.ID); ok {
		t.Errorf("the older login is still in the pool")
	}
	if removals := strings.Count(strings.Join(*calls, "\n"), "DELETE /credentials"); removals != 1 {
		t.Errorf("calls to the management API:\n%s", strings.Join(*calls, "\n"))
	}
}
