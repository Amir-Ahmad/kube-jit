package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/endpoints/request"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

// Never submit a mutation (even dry-run) before approval. PATCH describes
// intent, not the result of server-side merging, defaulting or admission.
func (h *Handler) editPreview(r *http.Request, info *request.RequestInfo, headers http.Header, body []byte, sa jit.ServiceAccount) *jit.EditDiff {
	if info.Verb != "patch" && info.Verb != "update" {
		return nil
	}
	if info.Resource == "secrets" {
		return &jit.EditDiff{Notice: "Hidden"}
	}
	unavailable := &jit.EditDiff{Notice: "Unavailable"}
	if !info.IsResourceRequest || info.Name == "" || len(headers.Values("Content-Type")) != 1 || len(headers.Values("Content-Encoding")) != 0 || len(body) > 1<<20 {
		return unavailable
	}
	media, _, err := mime.ParseMediaType(headers.Get("Content-Type"))
	if err != nil {
		return unavailable
	}
	var p preview
	if r.Method == http.MethodPatch {
		p.patch = true
		switch media {
		case "application/json-patch+json":
			return jsonPatchPreview(body)
		case "application/merge-patch+json", "application/strategic-merge-patch+json":
		case "application/apply-patch+yaml":
			body, err = yaml.ToJSON(body)
			if err != nil {
				return unavailable
			}
			p.Notice = "Apply"
		default:
			return unavailable
		}
	} else if r.Method != http.MethodPut || media != "application/json" || info.Subresource != "" {
		return unavailable
	}
	next := object(body)
	if next == nil {
		return unavailable
	}
	var old map[string]any
	if !p.patch {
		old = h.liveObject(r.Context(), r.URL.Path, sa)
		if old == nil {
			return unavailable
		}
	}
	p.fields("", old, next, 0)
	return &p.EditDiff
}

func object(data []byte) map[string]any {
	var obj map[string]any
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if !json.Valid(data) || d.Decode(&obj) != nil {
		return nil
	}
	return obj
}

// Read only the named resource, with the same impersonation as the edit.
func (h *Handler) liveObject(ctx context.Context, path string, sa jit.ServiceAccount) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	u := *h.target
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	req := &http.Request{Method: http.MethodGet, URL: &u, Header: http.Header{}}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Impersonate-User", username(sa))
	resp, err := h.transport.RoundTrip(req.WithContext(ctx))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (3<<20)+1))
	if err != nil || len(data) > 3<<20 {
		return nil
	}
	return object(data)
}

// Bound storage and watch traffic independently of gateway display limits.
const maxPreviewBytes = 16 << 10

type preview struct {
	jit.EditDiff
	patch bool
	size  int
}

func (p *preview) add(change jit.FieldChange) {
	encoded, _ := json.Marshal(change)
	p.size += len(encoded) + 1
	// Reserve space for the outer object, notice and truncation flag.
	if p.size > maxPreviewBytes-64 {
		p.Truncated = true
		return
	}
	p.Changes = append(p.Changes, change)
}

var pointerEscape = strings.NewReplacer("~", "~0", "/", "~1")

func (p *preview) fields(path string, old, next map[string]any, depth int) {
	keys := slices.AppendSeq(slices.Collect(maps.Keys(next)), maps.Keys(old))
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		if p.Truncated {
			return
		}
		before, existed := old[key]
		after, present := next[key]
		p.field(path+"/"+pointerEscape.Replace(key), before, existed, after, present, depth)
	}
}

func (p *preview) field(field string, before any, existed bool, after any, present bool, depth int) {
	if !p.patch && existed && present && reflect.DeepEqual(before, after) {
		return
	}
	a, aMap := before.(map[string]any)
	b, bMap := after.(map[string]any)
	if depth < 32 && bMap && (aMap || (!existed && len(b) > 0)) {
		p.fields(field, a, b, depth+1)
		return
	}
	// Strategic patches can merge lists by key; only compare PUT lists by index.
	oldList, oldOK := before.([]any)
	newList, newOK := after.([]any)
	if depth < 32 && oldOK && newOK {
		for i := range max(len(oldList), len(newList)) {
			if p.Truncated {
				return
			}
			var prev, next any
			if i < len(oldList) {
				prev = oldList[i]
			}
			if i < len(newList) {
				next = newList[i]
			}
			p.field(field+"/"+strconv.Itoa(i), prev, i < len(oldList), next, i < len(newList), depth+1)
		}
		return
	}
	change := jit.FieldChange{Op: "change", Path: field}
	switch {
	case !present || (p.patch && after == nil):
		change.Op = "remove"
	case p.patch:
		change.Op = "patch"
	case !existed:
		change.Op = "add"
	}
	if existed {
		change.Before = jsonValue(before)
	}
	if change.Op != "remove" {
		change.After = jsonValue(after)
	}
	p.add(change)
}

// Inputs are decoded JSON. Keep string quotes and distinguish null from absent.
func jsonValue(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func jsonPatchPreview(body []byte) *jit.EditDiff {
	var ops []struct {
		Op, Path, From string
		Value          json.RawMessage
	}
	unavailable := &jit.EditDiff{Notice: "Unavailable"}
	if json.Unmarshal(body, &ops) != nil || ops == nil {
		return unavailable
	}
	var p preview
	for _, op := range ops {
		change := jit.FieldChange{Op: op.Op, Path: op.Path}
		switch op.Op {
		case "add", "replace", "test":
			if op.Value == nil {
				return unavailable
			}
			change.After = jsonValue(op.Value)
		case "remove":
		case "move", "copy":
			change.From = op.From
		default:
			return unavailable
		}
		p.add(change)
		if p.Truncated {
			break
		}
	}
	return &p.EditDiff
}
