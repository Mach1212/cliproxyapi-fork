package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Resets give one of an account's limits back before its time. Claude gives an account grants
// of them, of several kinds: the five hours, the week, the Fable limit, or the five hours and
// the week together. Codex gives reset credits. The pool reads them with the account's usage
// page (quota.go). It uses one when the site asks, or by itself once the limit it gives back is
// used up, when the owner scheduled that. Using one clears the proxy's cooldown on the account,
// which would otherwise keep the account out until the time its limit named before.

// limitWeek names the week among the limits a scheduled reset waits for. The others are named
// as the provider names its limits of single models, such as "Fable".
const limitWeek = "week"

const (
	resultReset   = "reset"
	resultNothing = "nothing_to_reset"
)

const (
	// resetPatience is how long using a reset may take. It is not cut short when the site
	// stops waiting, so that a reset is never left halfway.
	resetPatience = 2 * time.Minute
	// scheduledWatch is how often the pool looks at the scheduled resets.
	scheduledWatch = 10 * time.Second
	// The watcher waits before it tries an account's scheduled reset again: after the page
	// said the limit is not used up after all, after a failure, at most.
	notUsedUpWait    = 2 * time.Minute
	failedWait       = time.Minute
	scheduledWaitMax = 30 * time.Minute
)

// reset is one of an account's resets as the provider has it: one of Claude's grants, which
// can hold several uses, or one of Codex's credits.
type reset struct {
	id   string
	kind string
	name string
	// left is how many uses it holds.
	left int
	// expires is zero for one that does not expire.
	expires time.Time
	// usable tells whether the provider takes it now: some wait for their limit to be used up.
	usable bool
	// next is set on the grant Claude names as the one to use next.
	next bool
	// waitsFor is the limit a scheduled use of it waits for, empty when it cannot wait.
	waitsFor string
}

// ResetOffer is one kind of an account's resets, as the site shows it.
type ResetOffer struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Count int    `json:"count"`
	// ExpiresAt is when the first of them expires, nil when none does.
	ExpiresAt *time.Time `json:"expires_at"`
	UsableNow bool       `json:"usable_now"`
	WaitsFor  string     `json:"waits_for,omitempty"`
}

// offers puts the account's resets together by kind, in the order the provider gave them.
func offers(resets []reset) []ResetOffer {
	out := []ResetOffer{}
	index := map[string]int{}
	for _, r := range resets {
		i, seen := index[r.kind]
		if !seen {
			i = len(out)
			index[r.kind] = i
			out = append(out, ResetOffer{Kind: r.kind, Name: r.name, WaitsFor: r.waitsFor})
		}
		offer := &out[i]
		offer.Count += r.left
		offer.UsableNow = offer.UsableNow || r.usable
		if !r.expires.IsZero() && (offer.ExpiresAt == nil || r.expires.Before(*offer.ExpiresAt)) {
			at := r.expires.UTC()
			offer.ExpiresAt = &at
		}
	}
	return out
}

// chooseReset chooses the reset of the kind to use: one the provider takes now before one it
// does not, then the one Claude names as next, then the one that expires first.
func chooseReset(resets []reset, kind string) (reset, bool) {
	var chosen reset
	found := false
	for _, r := range resets {
		if r.kind == kind && r.left > 0 && (!found || before(r, chosen)) {
			chosen, found = r, true
		}
	}
	return chosen, found
}

func before(a, b reset) bool {
	switch {
	case a.usable != b.usable:
		return a.usable
	case a.next != b.next:
		return a.next
	case a.expires.IsZero():
		return false
	case b.expires.IsZero():
		return true
	default:
		return a.expires.Before(b.expires)
	}
}

// claudeGrantKinds are Claude's kinds of reset: what each is called, and the limit a scheduled
// use of it waits for. The five hours are not among the limits the pool follows.
var claudeGrantKinds = map[string]struct{ name, waitsFor string }{
	"session": {"5-hour reset", ""},
	"weekly":  {"Weekly reset", limitWeek},
	"fable":   {"Fable reset", "Fable"},
	"full":    {"Full reset", limitWeek},
}

// readClaudeGrants reads the resets on Claude's usage page, which Claude calls the cedar_ember
// grants. It is false when the page does not say what resets there are, which is not the same as
// an account without any. A grant the pool cannot read is left out: it never fails the page.
func readClaudeGrants(raw json.RawMessage) ([]reset, bool) {
	var block *struct {
		Eligible bool              `json:"eligible"`
		Grants   []json.RawMessage `json:"grants"`
		Next     *string           `json:"next_grant_id"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &block) != nil || block == nil {
		return nil, false
	}
	if !block.Eligible {
		return nil, true
	}
	var resets []reset
	for _, rawGrant := range block.Grants {
		var grant struct {
			ID              string `json:"id"`
			ResetsLeft      int    `json:"resets_left"`
			EndsAt          string `json:"ends_at"`
			Paused          bool   `json:"paused"`
			UsableNow       bool   `json:"usable_now"`
			Clears          []any  `json:"clears"`
			Type            any    `json:"type"`
			GivesBackWeekly bool   `json:"gives_back_weekly"`
		}
		if json.Unmarshal(rawGrant, &grant) != nil || !validName(grant.ID) || grant.ResetsLeft < 1 || grant.Paused {
			continue
		}
		kind := claudeGrantKind(grant.GivesBackWeekly, grant.Type, grant.Clears)
		r := reset{
			id:       grant.ID,
			kind:     kind,
			name:     claudeGrantKinds[kind].name,
			left:     grant.ResetsLeft,
			usable:   grant.UsableNow,
			next:     block.Next != nil && *block.Next == grant.ID,
			waitsFor: claudeGrantKinds[kind].waitsFor,
		}
		if grant.EndsAt != "" {
			at, err := time.Parse(time.RFC3339Nano, grant.EndsAt)
			if err != nil {
				continue
			}
			r.expires = at
		}
		resets = append(resets, r)
	}
	return resets, true
}

// claudeGrantKind sorts a grant the way Claude Code does: one that gives back what Fable used
// of the week is a Fable reset, else its declared type, else what it clears says.
func claudeGrantKind(givesBackWeekly bool, declared any, clears []any) string {
	if givesBackWeekly {
		return "fable"
	}
	if name, _ := declared.(string); name == "session" || name == "weekly" || name == "full" {
		return name
	}
	session, other := false, false
	for _, limit := range clears {
		if limit == "five_hour" {
			session = true
		} else {
			other = true
		}
	}
	switch {
	case session && !other:
		return "session"
	case other && !session:
		return "weekly"
	default:
		return "full"
	}
}

// readCodexResets reads the reset credits OpenAI lists for a Codex account. OpenAI takes one only
// while the account's limit is used up: the page says how many it would take now.
func readCodexResets(body []byte, page usagePage) ([]reset, error) {
	var raw struct {
		Credits []struct {
			ID        string `json:"id"`
			ResetType string `json:"reset_type"`
			Status    string `json:"status"`
			Supported *bool  `json:"is_supported_by_plan"`
			ExpiresAt string `json:"expires_at"`
			Title     string `json:"title"`
		} `json:"credits"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.Credits == nil {
		return nil, errNotUsagePage
	}
	var resets []reset
	for _, credit := range raw.Credits {
		if credit.Status != "available" || (credit.Supported != nil && !*credit.Supported) || !validName(credit.ID) || credit.ResetType == "" {
			continue
		}
		r := reset{id: credit.ID, kind: credit.ResetType, name: strings.TrimSpace(credit.Title), left: 1, usable: page.resetsApplicable > 0}
		if r.name == "" {
			r.name = "Reset"
		}
		if credit.ResetType == "codex_rate_limits" {
			r.waitsFor = limitWeek
		}
		if credit.ExpiresAt != "" {
			at, err := time.Parse(time.RFC3339Nano, credit.ExpiresAt)
			if err != nil {
				continue
			}
			r.expires = at
		}
		resets = append(resets, r)
	}
	return resets, nil
}

// resetRefusal is a reset the provider did not use, or one the pool did not ask for. A final
// one is not worth asking for again: none is left, or the account's login is not taken. An
// unsettled one may have been used: asking again asks with the same request id.
type resetRefusal struct {
	message   string
	final     bool
	unsettled bool
}

func (r *resetRefusal) Error() string { return r.message }

// errNotUsedUp is a scheduled reset whose limit the account's page, read again, does not say is
// used up. Nothing is asked of the provider then.
var errNotUsedUp = errText("the limit is not used up")

// resetUses lets one use of a reset at a time go on for an account, and keeps the request id of
// a use the provider may have made without the pool hearing back, so that asking again cannot
// use a second reset. It also spaces out the watcher's tries of an account's scheduled reset,
// and notes which cooldown of the account the watcher has seen.
type resetUses struct {
	mu      sync.Mutex
	busy    map[string]bool
	pending map[string]pendingUse
	next    map[string]time.Time
	wait    map[string]time.Duration
	seen    map[string]time.Time
}

type pendingUse struct{ reset, request string }

func newResetUses() *resetUses {
	return &resetUses{busy: map[string]bool{}, pending: map[string]pendingUse{}, next: map[string]time.Time{}, wait: map[string]time.Duration{}, seen: map[string]time.Time{}}
}

// newCooldown tells whether the proxy's cooldown on the account, which lasts until until, is
// one the watcher has not seen yet, and notes it as seen.
func (u *resetUses) newCooldown(id string, until time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.seen[id].Equal(until) {
		return false
	}
	u.seen[id] = until
	return true
}

// begin takes the account's resets for one use. It is false while another use goes on.
func (u *resetUses) begin(id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.busy[id] {
		return false
	}
	u.busy[id] = true
	return true
}

func (u *resetUses) end(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.busy, id)
}

// requestID is the id to ask the provider with for the reset: that of the last use of it the
// provider may have made, else a new one.
func (u *resetUses) requestID(id, resetID string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if pending, ok := u.pending[id]; ok && pending.reset == resetID {
		return pending.request
	}
	request := uuid.NewString()
	u.pending[id] = pendingUse{reset: resetID, request: request}
	return request
}

// settle forgets the request id once the provider's answer said what became of it.
func (u *resetUses) settle(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.pending, id)
}

// due tells whether the watcher may try the account's scheduled reset at now.
func (u *resetUses) due(id string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return !now.Before(u.next[id])
}

// backOff has the watcher wait before it tries the account's scheduled reset again: first, and
// twice as long each time after, up to scheduledWaitMax.
func (u *resetUses) backOff(id string, now time.Time, first time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	wait := min(max(u.wait[id]*2, first), scheduledWaitMax)
	u.wait[id], u.next[id] = wait, now.Add(wait)
}

// restart lets the watcher try the account's scheduled reset at once.
func (u *resetUses) restart(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.wait, id)
	delete(u.next, id)
}

// useHeldReset uses one of the account's resets of the kind. The caller has begun a use of the
// account's resets. It reads the account's page first, for its resets as they are now; with
// waitFor set, it goes on only when that page says the limit is used up. Once the provider
// gives the limit back, the proxy's cooldown on the account goes, and the page is read again.
func (p *Pool) useHeldReset(ctx context.Context, auth *coreauth.Auth, kind, waitFor string) (string, error) {
	provider := strings.ToLower(auth.Provider)
	if provider != "claude" && provider != "codex" {
		return "", &resetRefusal{message: "This subscription has no resets.", final: true}
	}
	source := usageSources[provider]
	page, err := p.askUsage(ctx, auth, source)
	if err != nil {
		return "", fmt.Errorf("its usage page could not be read: %w", err)
	}
	p.probes.put(auth.ID, page)
	now := p.now()
	if waitFor != "" && !page.usedUp(waitFor, now) {
		return "", errNotUsedUp
	}
	chosen, ok := chooseReset(p.probes.resetsOf(auth.ID, now), kind)
	if !ok {
		return "", &resetRefusal{message: "The subscription has no such reset left.", final: true}
	}
	if !chosen.usable {
		return "", &resetRefusal{message: chosen.name + " can be used only once its limit is used up."}
	}
	result, err := p.redeem(ctx, auth, source, chosen, p.resets.requestID(auth.ID, chosen.id))
	var refusal *resetRefusal
	if err == nil || (errors.As(err, &refusal) && !refusal.unsettled) {
		p.resets.settle(auth.ID)
	}
	if err != nil {
		return "", err
	}
	if result == resultReset {
		if err := p.clearCooldown(ctx, auth.ID); err != nil {
			log.Errorf("pool: %s: a reset was used, but the proxy's cooldown stays: %v", auth.ID, err)
		}
		if page, err := p.askUsage(ctx, auth, source); err != nil {
			log.Warnf("pool: %s: its usage page could not be read after a reset: %v", auth.ID, err)
		} else {
			p.probes.put(auth.ID, page)
		}
	}
	return result, nil
}

// redeem asks the provider to use the reset. The request id makes asking again harmless. It
// answers resultReset or resultNothing, else why not.
func (p *Pool) redeem(ctx context.Context, auth *coreauth.Auth, source usageSource, r reset, requestID string) (string, error) {
	request := map[string]any{"auth_index": auth.EnsureIndex(), "method": "POST", "header": headerFor(auth, source)}
	var (
		body map[string]string
		read func(body []byte) (string, error)
	)
	switch strings.ToLower(auth.Provider) {
	case "claude":
		organization, _ := auth.Metadata["organization_uuid"].(string)
		if !validName(organization) {
			return "", &resetRefusal{message: "The account does not name its Claude organization. Sign it in again.", final: true}
		}
		request["url"] = "https://api.anthropic.com/api/organizations/" + url.PathEscape(organization) + "/reset_rate_limits"
		body = map[string]string{"program": "cedar_ember", "grant_id": r.id, "request_id": requestID}
		read = readClaudeClaim
	case "codex":
		request["url"] = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
		body = map[string]string{"redeem_request_id": requestID, "credit_id": r.id}
		read = readCodexConsume
	default:
		return "", &resetRefusal{message: "The pool cannot use this provider's resets.", final: true}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	request["data"] = string(encoded)
	answer, err := p.askProvider(ctx, request)
	if err != nil {
		return "", err
	}
	switch answer.StatusCode {
	case http.StatusOK:
		return read([]byte(answer.Body))
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", &resetRefusal{message: "The provider did not take the account's login. Sign it in again.", final: true}
	case http.StatusTooManyRequests:
		return "", &resetRefusal{message: "The provider is turning resets away for now. Try again in a little while."}
	default:
		return "", &resetRefusal{message: fmt.Sprintf("The provider answered HTTP %d. If the subscription is still used up in a moment, try again.", answer.StatusCode), unsettled: true}
	}
}

func readClaudeClaim(body []byte) (string, error) {
	var claim struct {
		Result string `json:"result"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(body, &claim)
	switch claim.Result {
	case "reset", "already_used":
		return resultReset, nil
	case "not_limited":
		return resultNothing, nil
	case "ineligible":
		message := "Claude does not let the account use that reset"
		if claim.Reason != "" {
			message += " (" + claim.Reason + ")"
		}
		return "", &resetRefusal{message: message + ".", final: true}
	case "cooldown":
		return "", &resetRefusal{message: "Claude does not take another reset yet. Try again later."}
	default:
		return "", &resetRefusal{message: "Claude could not confirm the reset. If the subscription is still used up in a moment, try again.", unsettled: true}
	}
}

func readCodexConsume(body []byte) (string, error) {
	var consumed struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &consumed)
	switch consumed.Code {
	case "reset", "already_redeemed":
		return resultReset, nil
	case "nothing_to_reset":
		return resultNothing, nil
	case "no_credit":
		return "", &resetRefusal{message: "OpenAI has no such reset left for the account.", final: true}
	default:
		return "", &resetRefusal{message: "OpenAI could not confirm the reset. If the subscription is still used up in a moment, try again.", unsettled: true}
	}
}

// clearCooldown has the proxy try the account again at once, as if its limit had not been used
// up, and forgets what was known of its use, which is of before. Its page is read again at the
// next round.
func (p *Pool) clearCooldown(ctx context.Context, id string) error {
	auth, _, err := p.manager.ResetQuota(ctx, id)
	if err != nil {
		return err
	}
	if auth == nil {
		return notFound("there is no such subscription")
	}
	p.probes.forget(id, p.now())
	return nil
}

// Cooldown is how the proxy holds an account back after a refusal, such as for a used-up limit.
type Cooldown struct {
	// Until is when the proxy tries the account again, or all of the models below.
	Until time.Time `json:"until"`
	// Models are the models it holds back, left out when it holds back the whole account.
	Models []string `json:"models,omitempty"`
}

// cooldownOf is how the proxy holds the account back now, nil while it does not.
func cooldownOf(auth *coreauth.Auth, now time.Time) *Cooldown {
	var whole, some time.Time
	var models []string
	for _, view := range coreauth.CooldownSnapshotForAuth(auth, now) {
		switch {
		case view.Scope == "credential":
			if view.RetryAt.After(whole) {
				whole = view.RetryAt
			}
		case view.ModelKey != "":
			models = append(models, view.ModelKey)
			if view.RetryAt.After(some) {
				some = view.RetryAt
			}
		}
	}
	switch {
	case !whole.IsZero():
		return &Cooldown{Until: whole.UTC()}
	case len(models) > 0:
		return &Cooldown{Until: some.UTC(), Models: models}
	default:
		return nil
	}
}

// limitUsedUp tells whether the limit is used up as far as the pool knows: limitWeek for the
// week, else the name of a model limit.
func (p *Pool) limitUsedUp(auth *coreauth.Auth, limit string, now time.Time) bool {
	if limit == limitWeek {
		week := p.weeklyOf(auth, now)
		return week.UsedKnown && week.Used >= 1
	}
	for _, model := range p.probes.modelLimits(auth.ID, now) {
		if strings.EqualFold(model.Model, limit) {
			return model.Used >= 1
		}
	}
	return false
}

// watchScheduledResets uses the scheduled resets whose limit is used up as far as the pool
// knows, or whose account the proxy holds back. A cooldown the watcher has not seen yet, which is
// how hitting the limit shows first, is looked at at once, even while the watcher waits after an
// earlier try. Each reset is used only once the account's page, read again, says its limit is
// used up. One whose reset is gone is forgotten, whatever its limit says.
func (p *Pool) watchScheduledResets(ctx context.Context) {
	now := p.now()
	for id, scheduled := range p.state.scheduledResets() {
		if p.forgetGoneReset(id, scheduled) || scheduled.GaveUp {
			continue
		}
		auth, ok := p.manager.GetByID(id)
		if !ok || auth == nil || auth.Disabled {
			continue
		}
		cooldown := cooldownOf(auth, now)
		fresh := cooldown != nil && p.resets.newCooldown(id, cooldown.Until)
		if !fresh && (!p.resets.due(id, now) || (cooldown == nil && !p.limitUsedUp(auth, scheduled.WaitsFor, now))) {
			continue
		}
		if !p.resets.begin(id) {
			continue
		}
		p.background.Add(1)
		go func() {
			defer p.background.Done()
			defer p.resets.end(id)
			p.useScheduledReset(ctx, auth, scheduled)
		}()
	}
}

// forgetGoneReset forgets the account's scheduled reset once the account has none of its kind left:
// it expired, or was used some other way. It tells whether that is so.
func (p *Pool) forgetGoneReset(id string, scheduled ScheduledReset) bool {
	if !p.probes.noneLeft(id, scheduled.Kind, p.now()) {
		return false
	}
	log.Infof("pool: %s: its scheduled %s is forgotten: the account has none left", id, strings.ToLower(scheduled.Name))
	if err := p.state.unscheduleReset(id, scheduled.Since); err != nil {
		log.Errorf("pool: %s: saving its scheduled reset: %v", id, err)
	}
	return true
}

// useScheduledReset tries the account's scheduled reset, and notes what became of it.
func (p *Pool) useScheduledReset(ctx context.Context, auth *coreauth.Auth, scheduled ScheduledReset) {
	result, err := p.useHeldReset(ctx, auth, scheduled.Kind, scheduled.WaitsFor)
	now := p.now()
	var refusal *resetRefusal
	switch {
	case errors.Is(err, errNotUsedUp):
		p.resets.backOff(auth.ID, now, notUsedUpWait)
		return
	case err == nil && result == resultReset:
		p.resets.restart(auth.ID)
		log.Infof("pool: %s: used its scheduled %s", auth.ID, strings.ToLower(scheduled.Name))
		err = p.state.unscheduleReset(auth.ID, scheduled.Since)
	case err == nil:
		p.resets.backOff(auth.ID, now, probeWait)
		err = p.state.noteScheduledResetProblem(auth.ID, scheduled.Since, "The provider said nothing was used up, and kept the reset.", false)
	case errors.As(err, &refusal):
		if !refusal.final {
			p.resets.backOff(auth.ID, now, failedWait)
		}
		err = p.state.noteScheduledResetProblem(auth.ID, scheduled.Since, refusal.message, refusal.final)
	default:
		p.resets.backOff(auth.ID, now, failedWait)
		log.Warnf("pool: %s: its scheduled reset: %v", auth.ID, err)
		err = p.state.noteScheduledResetProblem(auth.ID, scheduled.Since, "The pool could not reach the provider. It tries again.", false)
	}
	if err != nil {
		log.Errorf("pool: %s: saving its scheduled reset: %v", auth.ID, err)
	}
}

func (p *Pool) apiUseReset(r *http.Request) (any, error) {
	id := r.PathValue("id")
	auth, ok := p.manager.GetByID(id)
	if !ok || auth == nil {
		return nil, notFound("there is no such subscription")
	}
	var body struct {
		Kind string `json:"kind"`
	}
	if err := readJSON(r, &body); err != nil {
		return nil, err
	}
	if !p.resets.begin(id) {
		return nil, badRequest("A reset is being used on this subscription right now.")
	}
	defer p.resets.end(id)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), resetPatience)
	defer cancel()
	result, err := p.useHeldReset(ctx, auth, body.Kind, "")
	if err != nil {
		return nil, err
	}
	// The site asks for the subscriptions next: the reset just used may be the scheduled one.
	if scheduled, ok := p.state.scheduledReset(id); ok {
		p.forgetGoneReset(id, scheduled)
	}
	return map[string]string{"result": result}, nil
}

func (p *Pool) apiClearCooldown(r *http.Request) (any, error) {
	id := r.PathValue("id")
	if err := p.knownSubscription(id); err != nil {
		return nil, err
	}
	return nil, p.clearCooldown(r.Context(), id)
}

func (p *Pool) apiScheduleReset(r *http.Request) (any, error) {
	id := r.PathValue("id")
	if err := p.knownSubscription(id); err != nil {
		return nil, err
	}
	var body struct {
		Kind string `json:"kind"`
	}
	if err := readJSON(r, &body); err != nil {
		return nil, err
	}
	now := p.now()
	for _, offer := range offers(p.probes.resetsOf(id, now)) {
		if offer.Kind != body.Kind {
			continue
		}
		if offer.WaitsFor == "" {
			return nil, badRequest(offer.Name + " cannot wait for a limit. Use it now instead.")
		}
		scheduled := ScheduledReset{Kind: offer.Kind, Name: offer.Name, WaitsFor: offer.WaitsFor, Since: now.UTC()}
		if err := p.state.scheduleReset(id, scheduled); err != nil {
			return nil, err
		}
		p.resets.restart(id)
		return scheduled, nil
	}
	return nil, badRequest("The subscription has no such reset.")
}

func (p *Pool) apiUnscheduleReset(r *http.Request) (any, error) {
	id := r.PathValue("id")
	if err := p.knownSubscription(id); err != nil {
		return nil, err
	}
	return nil, p.state.unscheduleReset(id, time.Time{})
}
