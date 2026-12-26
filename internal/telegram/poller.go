package telegram

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
)

const (
	pendingIndex  = "pendingTelegram"
	maxPolls      = 8
	maxAttempts   = 4
	credentialTTL = 30 * time.Second
)

type poller struct {
	cache     client.Reader
	apiReader client.Reader
	handle    approval.DecisionHandler
	rotated   chan<- event.GenericEvent

	gateways map[client.ObjectKey]cachedGateway
	bots     map[int64]*botState
	wake     chan struct{}
	slots    chan struct{}
	workers  sync.WaitGroup
}

type cachedGateway struct {
	version   string
	refreshAt time.Time
	bot       *Bot
}

// Only one worker owns a bot's offset and retry state at a time.
type botState struct {
	running   atomic.Bool
	cancel    context.CancelFunc
	token     string
	backoff   time.Duration
	namespace string
	offset    int64
	attempts  map[int64]int
}

func newPoller(cache, apiReader client.Reader, handle approval.DecisionHandler, rotated chan<- event.GenericEvent) *poller {
	return &poller{
		cache: cache, apiReader: apiReader, handle: handle, rotated: rotated,
		gateways: make(map[client.ObjectKey]cachedGateway),
		bots:     make(map[int64]*botState),
		slots:    make(chan struct{}, maxPolls),
		wake:     make(chan struct{}, 1),
	}
}

// SetupWithManager registers one bot-wide update consumer on the elected manager.
func SetupWithManager(mgr ctrl.Manager, handle approval.DecisionHandler, rotated chan<- event.GenericEvent) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &jit.JITAccessRequest{}, pendingIndex, pendingPrompt); err != nil {
		return err
	}
	p := newPoller(mgr.GetCache(), mgr.GetAPIReader(), handle, rotated)
	for _, obj := range []client.Object{&jit.JITAccessRequest{}, &jit.JITApprovalGateway{}} {
		informer, err := mgr.GetCache().GetInformer(context.Background(), obj)
		if err != nil {
			return err
		}
		_, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
			AddFunc:    func(any) { p.signal() },
			UpdateFunc: func(any, any) { p.signal() },
			DeleteFunc: func(any) { p.signal() },
		})
		if err != nil {
			return err
		}
	}
	return mgr.Add(p)
}

func isPending(q *jit.JITAccessRequest) bool {
	return q.Status.Decision == "" && q.DeletionTimestamp == nil && q.Spec.Approval.ApprovalGatewayRef != nil
}

func pendingPrompt(o client.Object) []string {
	// Include requests whose receipt hasn't reached the informer yet.
	q := o.(*jit.JITAccessRequest)
	if isPending(q) && (q.Status.Prompt == nil || q.Status.Prompt.Provider == providerName) {
		return []string{"pending"}
	}
	return nil
}

func (*poller) NeedLeaderElection() bool { return true }

// Coalesce events: each pass reads the latest indexed state.
func (p *poller) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *poller) Start(ctx context.Context) error {
	defer p.workers.Wait()
	for ctx.Err() == nil {
		var refresh <-chan time.Time
		if err := p.pollOnce(ctx); err != nil {
			log.FromContext(ctx).Error(err, "Cannot list pending prompts")
			refresh = time.After(time.Second)
		} else {
			// Secrets aren't watched. Only active gateways need a refresh timer.
			var next time.Time
			for _, g := range p.gateways {
				if next.IsZero() || g.refreshAt.Before(next) {
					next = g.refreshAt
				}
			}
			if !next.IsZero() {
				refresh = time.After(time.Until(next))
			}
		}
		select {
		case <-ctx.Done():
		case <-p.wake:
		case <-refresh:
		}
	}
	return nil
}

// Polling credentials are short-lived and only kept for active gateways. Don't
// grant list/watch access to Secrets. Dispatch always re-reads the real Secret.
func (p *poller) gateway(ctx context.Context, key client.ObjectKey) (*Bot, bool, error) {
	var g jit.JITApprovalGateway
	if err := p.cache.Get(ctx, key, &g); err != nil {
		delete(p.gateways, key)
		return nil, false, err
	}
	if entry, ok := p.gateways[key]; ok && entry.version == g.ResourceVersion && time.Now().Before(entry.refreshAt) {
		return entry.bot, false, nil
	}
	if g.Spec.Telegram == nil {
		delete(p.gateways, key)
		return nil, false, nil
	}
	b, err := NewBot(ctx, p.apiReader, &g)
	ttl := credentialTTL
	if err != nil {
		ttl = 2 * time.Second
	}
	p.gateways[key] = cachedGateway{version: g.ResourceVersion, refreshAt: time.Now().Add(ttl), bot: b}
	return b, true, err
}

func (p *poller) pollOnce(ctx context.Context) error {
	var pending jit.JITAccessRequestList
	if err := p.cache.List(ctx, &pending, client.MatchingFields{pendingIndex: "pending"}); err != nil {
		return err
	}
	keys := make(map[string]client.ObjectKey)
	gateways := make(map[client.ObjectKey][]*jit.JITAccessRequest)
	for i := range pending.Items {
		q := &pending.Items[i]
		keys[string(q.UID)] = client.ObjectKeyFromObject(q)
		if q.Status.Prompt != nil {
			key := client.ObjectKey{Namespace: q.Namespace, Name: q.Spec.Approval.ApprovalGatewayRef.Name}
			gateways[key] = append(gateways[key], q)
		}
	}
	maps.DeleteFunc(p.gateways, func(key client.ObjectKey, _ cachedGateway) bool { return gateways[key] == nil })
	// getUpdates consumes a bot-wide queue. Several gateways may share a bot.
	bots := make(map[int64]*Bot)
	for key, requests := range gateways {
		b, refreshed, err := p.gateway(ctx, key)
		if err != nil {
			log.FromContext(ctx).Error(err, "Cannot load Telegram gateway", "gateway", key)
		}
		if b == nil {
			continue
		}
		if refreshed && p.rotated != nil {
			for _, q := range requests {
				if !b.Matches(q.Status.Prompt) {
					// The Secret may have rotated to a different bot without a gateway event.
					select {
					case p.rotated <- event.GenericEvent{Object: q}:
					case <-ctx.Done():
						return nil
					}
				}
			}
		}
		bots[b.id] = b
		if p.bots[b.id] == nil {
			p.bots[b.id] = &botState{namespace: key.Namespace}
		}
	}
	for id, s := range p.bots {
		if b := bots[id]; b == nil || b.token != s.token {
			if s.cancel != nil {
				s.cancel()
			}
			if b == nil && !s.running.Load() {
				delete(p.bots, id)
			}
		}
	}
	for id, b := range bots {
		s := p.bots[id]
		if !s.running.CompareAndSwap(false, true) {
			continue
		}
		pollCtx, cancel := context.WithCancel(ctx)
		s.cancel, s.token = cancel, b.token
		p.workers.Go(func() {
			defer p.signal()
			defer s.running.Store(false)
			defer cancel()
			select {
			case p.slots <- struct{}{}:
			case <-pollCtx.Done():
				return
			}
			// Cancel an idle poll when the last request resolves, but let a
			// received batch finish answering callbacks under the manager context.
			updates, err := b.updates(pollCtx, s.offset)
			<-p.slots
			if err == nil {
				err = p.process(ctx, b, keys, s, updates)
			}
			if err == nil {
				s.backoff = 0
				return
			}
			if pollCtx.Err() != nil {
				return
			}
			log.FromContext(ctx).Error(err, "Cannot process Telegram updates", "botID", id)
			s.backoff = min(max(2*s.backoff, 500*time.Millisecond), 15*time.Second)
			select {
			case <-pollCtx.Done():
			case <-time.After(wait.Jitter(s.backoff, 0.2)):
			}
		})
	}
	return nil
}

var errNotReady = errors.New("Telegram prompt not yet recorded")

// Hold Telegram's acknowledgement at the first retryable update, but continue
// processing other requests in this batch. Completed updates behind the gap
// are skipped on replay. Telegram retains unacknowledged work across restarts.
func (p *poller) process(ctx context.Context, b *Bot, keys map[string]client.ObjectKey, s *botState, updates []update) error {
	if s.attempts == nil {
		s.attempts = make(map[int64]int)
	}
	const done = -1
	blocked := make(map[string]bool)
	var failures []error
	// Don't wait for another poll on a cache miss: the decision deadline may
	// be close. Share one live list per batch only to route to an uncached Get.
	liveRoutes := sync.OnceValues(func() (map[string]client.ObjectKey, error) {
		var live jit.JITAccessRequestList
		if err := p.apiReader.List(ctx, &live, client.InNamespace(s.namespace)); err != nil {
			return nil, err
		}
		routes := make(map[string]client.ObjectKey, len(live.Items))
		for i := range live.Items {
			q := &live.Items[i]
			routes[string(q.UID)] = client.ObjectKeyFromObject(q)
		}
		return routes, nil
	})
	for _, u := range updates {
		cb := u.Callback
		uid, action := cb.parts()
		if cb.ID == "" || uid == "" || action == "" || s.attempts[u.ID] == done {
			if len(blocked) == 0 {
				s.offset = u.ID + 1
			}
			continue
		}
		if blocked[uid] {
			continue
		}
		s.attempts[u.ID]++
		key, found := keys[uid]
		var err error
		if !found {
			var routes map[string]client.ObjectKey
			routes, err = liveRoutes()
			key, found = routes[uid]
		}
		accepted := false
		if found {
			accepted, err = p.dispatch(ctx, key, b, cb)
		}
		if err != nil && s.attempts[u.ID] < maxAttempts {
			blocked[uid] = true
			failures = append(failures, err)
			continue
		}
		text := "Not authorized or request no longer pending."
		if err != nil {
			log.FromContext(ctx).Error(err, "Telegram callback retries exhausted", "botID", b.id, "updateID", u.ID)
			text = "Could not record decision. Please try again."
		} else if accepted {
			text = "Decision recorded."
		}
		if err := b.answer(ctx, cb, text); err != nil {
			log.FromContext(ctx).Error(err, "Cannot answer Telegram callback")
		}
		s.attempts[u.ID] = done
		if len(blocked) == 0 {
			s.offset = u.ID + 1
		}
	}
	maps.DeleteFunc(s.attempts, func(id int64, _ int) bool { return id < s.offset })
	return errors.Join(failures...)
}

// Cached keys only route updates. Authenticate against the live request, gateway
// and credentials, including on replay after a leader change.
func (p *poller) dispatch(ctx context.Context, key client.ObjectKey, source *Bot, cb callback) (bool, error) {
	var q jit.JITAccessRequest
	if err := p.apiReader.Get(ctx, key, &q); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	uid, action := cb.parts()
	if string(q.UID) != uid || !isPending(&q) {
		return false, nil
	}
	gateway, err := approval.GatewayForRequest(ctx, p.apiReader, &q)
	if err != nil {
		return false, err
	}
	if gateway.Spec.Telegram == nil {
		return false, nil
	}
	b, err := NewBot(ctx, p.apiReader, gateway)
	if err != nil {
		return false, err
	}
	if b.token != source.token || b.config.ChatID != cb.Message.Chat.ID || !slices.Contains(b.config.ApproverIDs, cb.From.ID) {
		return false, nil
	}
	// Both initial delivery and a replacement after a gateway change can
	// race the status write. Never authorize against the wrong receipt.
	id, ok := b.messageID(q.Status.Prompt)
	if !ok {
		return false, errNotReady
	}
	if id != cb.Message.ID {
		return false, nil
	}
	d := approval.Decision{ApproverID: providerName + ":" + strconv.FormatInt(cb.From.ID, 10)}
	switch action {
	case "once":
		d.Action = "ApprovedOnce"
	case "deny":
		d.Action = "Denied"
	default:
		m, err := strconv.ParseInt(action, 10, 32)
		if err != nil || m <= 0 || strconv.FormatInt(m, 10) != action {
			return false, nil
		}
		d.Action, d.Minutes = "ApprovedTimed", int32(m)
	}
	return p.handle(ctx, &q, d)
}
