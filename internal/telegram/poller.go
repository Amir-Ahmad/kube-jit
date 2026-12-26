package telegram

import (
	"context"
	"slices"
	"strconv"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

const pendingIndex = "pendingTelegram"

// Decision is an authenticated button selection. The controller checks whether
// the policy still permits the action and duration before writing status.
type Decision struct {
	Action     string
	ApproverID int64
	Minutes    int32
}

// DecisionHandler reports whether a decision was accepted. Errors cause retries.
type DecisionHandler func(context.Context, *jit.JITAccessRequest, Decision) (bool, error)

type poller struct {
	cache     client.Reader
	apiReader client.Reader
	handle    DecisionHandler
}

// SetupWithManager registers one bot-wide update consumer on the elected manager.
func SetupWithManager(mgr ctrl.Manager, handle DecisionHandler) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &jit.JITAccessRequest{}, pendingIndex, pendingPrompt); err != nil {
		return err
	}
	return mgr.Add(&poller{cache: mgr.GetCache(), apiReader: mgr.GetAPIReader(), handle: handle})
}

func isPending(q *jit.JITAccessRequest) bool {
	return q.Status.Decision == "" && q.DeletionTimestamp == nil &&
		q.Status.TelegramMessage != nil && q.Spec.Approval.ApprovalGatewayRef != nil
}

func pendingPrompt(o client.Object) []string {
	if isPending(o.(*jit.JITAccessRequest)) {
		return []string{"pending"}
	}
	return nil
}

func (*poller) NeedLeaderElection() bool { return true }

func (p *poller) Start(ctx context.Context) error {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	offsets := make(map[int64]int64)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if err := p.pollOnce(ctx, offsets); err != nil {
				log.FromContext(ctx).Error(err, "Cannot list pending prompts")
			}
		}
	}
}

func (p *poller) pollOnce(ctx context.Context, offsets map[int64]int64) error {
	var pending jit.JITAccessRequestList
	if err := p.cache.List(ctx, &pending, client.MatchingFields{pendingIndex: "pending"}); err != nil {
		return err
	}
	keys := make(map[string]client.ObjectKey)
	gateways := make(map[client.ObjectKey]bool)
	for i := range pending.Items {
		q := &pending.Items[i]
		keys[string(q.UID)] = client.ObjectKeyFromObject(q)
		gateways[gatewayKey(q)] = true
	}
	// getUpdates consumes a bot-wide queue. Several gateways may share a bot.
	bots := make(map[int64]*Bot)
	for key := range gateways {
		b, err := loadBot(ctx, p.apiReader, key)
		if err != nil {
			log.FromContext(ctx).Error(err, "Cannot load Telegram gateway", "gateway", key)
			continue
		}
		bots[b.id] = b
	}
	for id := range offsets {
		if bots[id] == nil {
			delete(offsets, id)
		}
	}
	for id, b := range bots {
		next, err := p.pollBot(ctx, b, keys, offsets[id])
		offsets[id] = next
		if err != nil {
			log.FromContext(ctx).Error(err, "Cannot process Telegram updates", "botID", id)
		}
	}
	return nil
}

func (p *poller) pollBot(ctx context.Context, b *Bot, keys map[string]client.ObjectKey, offset int64) (int64, error) {
	updates, err := b.updates(ctx, offset)
	if err != nil {
		return offset, err
	}
	for _, u := range updates {
		cb := u.Callback
		uid, _ := cb.parts()
		if key, ok := keys[uid]; ok && cb.ID != "" {
			accepted, err := p.dispatch(ctx, key, b, cb)
			if err != nil {
				// Retry the same update if the status write failed.
				return offset, err
			}
			if err := b.answer(ctx, cb, accepted); err != nil {
				log.FromContext(ctx).Error(err, "Cannot answer Telegram callback")
			}
		}
		offset = u.ID + 1
	}
	return offset, nil
}

// Cached keys only route updates. Authenticate against the live request, gateway
// and credentials, including on replay after a leader change.
func (p *poller) dispatch(ctx context.Context, key client.ObjectKey, source *Bot, cb callback) (bool, error) {
	var q jit.JITAccessRequest
	if err := p.apiReader.Get(ctx, key, &q); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	uid, action := cb.parts()
	msg := q.Status.TelegramMessage
	if string(q.UID) != uid || !isPending(&q) || msg.BotID != source.id ||
		msg.MessageID != cb.Message.ID || msg.ChatID != cb.Message.Chat.ID {
		return false, nil
	}
	b, err := ForRequest(ctx, p.apiReader, &q)
	if err != nil {
		return false, err
	}
	if b.token != source.token || !b.Matches(msg) || !slices.Contains(b.config.ApproverIDs, cb.From.ID) {
		return false, nil
	}
	d := Decision{ApproverID: cb.From.ID}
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
