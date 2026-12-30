//go:build preview

package telegram

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

// TELEGRAM_CHAT_ID=... TELEGRAM_TOKEN=op://... op run -- go test -tags preview -run '^TestSendPreview$' -count=1 ./internal/telegram
func TestSendPreview(t *testing.T) {
	chat, err := strconv.ParseInt(os.Getenv("TELEGRAM_CHAT_ID"), 10, 64)
	require.NoError(t, err)
	bot, err := newBot(jit.Telegram{ChatID: chat}, os.Getenv("TELEGRAM_TOKEN"))
	require.NoError(t, err)
	q := &jit.JITAccessRequest{}
	q.Name = "access-preview"
	q.Spec = jit.RequestSpec{
		Caller:                  jit.ServiceAccount{Namespace: "paseo", Name: "kube-jit-requester"},
		PolicyRef:               jit.PolicyRef{Name: "paseo-edit", Generation: 1},
		ExecutionServiceAccount: jit.ServiceAccount{Namespace: "kube-jit", Name: "kube-jit-edit"},
		Method:                  "PUT",
		Verb:                    "update",
		Path:                    "/apis/apps/v1/namespaces/paseo/deployments/paseo-manual",
		Preview: &jit.RequestPreview{Format: "diff", Content: `+ metadata.annotations["example.org/owner"]: "platform"
- metadata.annotations["example.org/temporary"]: "true"
~ spec.replicas: 3 → 5
~ spec.template.spec.containers[0].image: "paseo:v1.2" → "paseo:v1.3"
~ spec.template.spec.containers[0].resources.limits.memory: "512Mi" → "1Gi"`},
		RequestSHA256: strings.Repeat("0123456789abcdef", 4),
		ExpiresAt:     metav1.NewTime(time.Now().Add(2 * time.Minute)),
	}
	q.Spec.Approval.AllowedMinutes = []int32{5}
	// No UID separator: preview callbacks cannot identify a request.
	_, err = bot.sendPrompt(t.Context(), "<i>Preview · buttons inactive</i>\n\n"+promptText(q), "preview-", q.Spec.Approval.AllowedMinutes)
	require.NoError(t, err)
}
