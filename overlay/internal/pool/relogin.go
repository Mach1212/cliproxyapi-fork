package pool

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// An account signed in again is the subscription it was. The proxy names a login's file after
// more than its account: a Codex login after the plan the account has. The same account,
// signed in after its plan changed, gets a file of its own, which would be a subscription
// without the rule its owner set. Upstream replaces the older file of a Claude or xAI account
// it saves under a new name itself; a Codex one it leaves.
//
// So the pool replaces it: of two logins of one account, the newer takes the older one's
// place. It keeps its own rule and scheduled reset if it has them, else it gets the older
// login's, and the older login is taken out of the proxy. The usage figures keep the login
// that served them, and say which subscription took its place (State.replacedLogins).

// accountOf names the account a login is of, empty when the login does not say. A Codex
// workspace's members share its account_id, and a Claude organization's its uuid: each
// member's login is an account of its own.
func accountOf(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	value := func(key string) string {
		text, _ := auth.Metadata[key].(string)
		return strings.TrimSpace(text)
	}
	switch strings.ToLower(auth.Provider) {
	case "codex":
		if account, email := value("account_id"), strings.ToLower(value("email")); account != "" && email != "" {
			return "codex/" + account + "/" + email
		}
	case "claude":
		if member := value("account_uuid"); member != "" {
			return "claude/" + value("organization_uuid") + "/" + member
		}
	}
	return ""
}

// renewedAt is when the login's tokens were last renewed, by a sign-in or a refresh, as the
// proxy wrote it into the login's file.
func renewedAt(auth *coreauth.Auth) time.Time {
	if text, ok := auth.Metadata["last_refresh"].(string); ok {
		if at, err := time.Parse(time.RFC3339, strings.TrimSpace(text)); err == nil {
			return at
		}
	}
	return auth.UpdatedAt
}

// newerLogin orders the logins of one account newest first: the one a sign-in just made, then
// by when their tokens were last renewed, then by id, so that every look agrees.
func newerLogin(a, b *coreauth.Auth, signedIn string) bool {
	if (a.ID == signedIn) != (b.ID == signedIn) {
		return a.ID == signedIn
	}
	if renewedA, renewedB := renewedAt(a), renewedAt(b); !renewedA.Equal(renewedB) {
		return renewedA.After(renewedB)
	}
	return a.ID > b.ID
}

// replaceRelogins leaves one login of each account, the newest. signedIn is the login a sign-in
// through the site API just made, empty for none. Taking a login out needs the management API.
func (p *Pool) replaceRelogins(ctx context.Context, signedIn string) {
	if p.cfg.ManagementKeyFile == "" {
		return
	}
	p.relogins.Lock()
	defer p.relogins.Unlock()
	accounts := map[string][]*coreauth.Auth{}
	for _, auth := range p.manager.List() {
		if account := accountOf(auth); account != "" {
			accounts[account] = append(accounts[account], auth)
		}
	}
	for _, logins := range accounts {
		if len(logins) < 2 {
			continue
		}
		sort.Slice(logins, func(i, j int) bool { return newerLogin(logins[i], logins[j], signedIn) })
		kept := logins[0].ID
		// Newest first, so the older login whose rule the kept one gets is the latest that had one.
		for _, older := range logins[1:] {
			if err := p.replaceLogin(ctx, older.ID, kept); err != nil {
				log.Warnf("pool: %s is a login of the account %s is, and could not be taken out: %v", older.ID, kept, err)
				continue
			}
			log.Infof("pool: %s signed the account of %s in again: it takes its place and keeps its rule", kept, older.ID)
		}
	}
}

// replaceLogin hands older's rule and scheduled reset to kept, where it has none of its own,
// and takes older out of the proxy.
func (p *Pool) replaceLogin(ctx context.Context, older, kept string) error {
	if err := p.state.handOver(older, kept); err != nil {
		return err
	}
	err := p.management(ctx, http.MethodDelete, "/credentials?name="+url.QueryEscape(older), nil, nil)
	var refused *managementError
	if err != nil && !(errors.As(err, &refused) && refused.Status == http.StatusNotFound) {
		return err
	}
	return p.state.removeSubscription(older)
}

// replaced names each login the pool replaced, with the subscription that took its place, for
// the usage figures, which keep the login that served them. A name the proxy uses again for a
// login is that login's.
func (p *Pool) replaced() map[string]string {
	out := map[string]string{}
	for older, successor := range p.state.replacedLogins() {
		if _, live := p.manager.GetByID(older); !live {
			out[older] = successor
		}
	}
	return out
}
