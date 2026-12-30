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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/yaml"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

// Never submit a mutation (even dry-run) before approval. PATCH describes
// intent, not the result of server-side merging, defaulting or admission.
func (h *Handler) requestPreview(r *http.Request, info *request.RequestInfo, headers http.Header, body []byte, sa jit.ServiceAccount) *jit.RequestPreview {
	if info.Subresource == "exec" {
		return textPreview(execPreview(r.URL.Query()))
	}
	switch info.Verb {
	case "create", "patch", "update", "delete", "deletecollection":
	default:
		return nil
	}
	if info.Resource == "secrets" || info.Resource == "tokenreviews" {
		return textPreview("Sensitive resource hidden")
	}
	unavailable := textPreview("Preview unavailable")
	if !info.IsResourceRequest {
		return unavailable
	}
	if info.Verb == "delete" || info.Verb == "deletecollection" {
		content := "Delete " + strconv.Quote(r.URL.Path)
		q := r.URL.Query()
		for _, key := range []string{"labelSelector", "fieldSelector"} {
			if value := q.Get(key); value != "" {
				content += "\n" + key + ": " + strconv.Quote(value)
			}
		}
		return textPreview(content)
	}
	if (info.Verb != "create" && info.Name == "") || len(headers.Values("Content-Type")) != 1 || len(headers.Values("Content-Encoding")) != 0 || len(body) > 1<<20 {
		return unavailable
	}
	media, _, err := mime.ParseMediaType(headers.Get("Content-Type"))
	if err != nil {
		return unavailable
	}
	var p preview
	switch info.Verb {
	case "create":
		if info.Subresource != "" || (media != "application/json" && media != "application/yaml") {
			return unavailable
		}
		if media == "application/yaml" {
			body, err = yaml.YAMLToJSON(body)
		}
		if err != nil || object(body) == nil {
			return unavailable
		}
		manifest, err := yaml.JSONToYAML(body)
		if err != nil {
			return unavailable
		}
		return boundedPreview("yaml", strings.TrimSuffix(string(manifest), "\n"))
	case "patch":
		p.patch = true
		switch media {
		case "application/json-patch+json":
			return jsonPatchPreview(body)
		case "application/merge-patch+json", "application/strategic-merge-patch+json":
		case "application/apply-patch+yaml":
			if !json.Valid(body) {
				body, err = yaml.YAMLToJSON(body)
				if err != nil {
					return unavailable
				}
			}
			p.add("Apply: omitted fields may also change")
		default:
			return unavailable
		}
	case "update":
		if media != "application/json" || info.Subresource != "" {
			return unavailable
		}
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
	return p.result()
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
	lines     strings.Builder
	patch     bool
	truncated bool
	size      int
}

func textPreview(content string) *jit.RequestPreview { return boundedPreview("text", content) }

func boundedPreview(format, content string) *jit.RequestPreview {
	var p preview
	for line := range strings.SplitSeq(content, "\n") {
		p.add(line)
		if p.truncated {
			break
		}
	}
	return &jit.RequestPreview{Format: format, Content: p.lines.String(), Truncated: p.truncated}
}

func (p *preview) result() *jit.RequestPreview {
	if p.lines.Len() == 0 && !p.truncated {
		return textPreview("No field changes detected")
	}
	return &jit.RequestPreview{Format: "diff", Content: p.lines.String(), Truncated: p.truncated}
}

func (p *preview) add(line string) {
	// JSON quotes cost as much as the escaped newline. Reserve the envelope too.
	p.size += len(jsonValue(line))
	if p.size > maxPreviewBytes-64 {
		p.truncated = true
		return
	}
	if p.lines.Len() > 0 {
		p.lines.WriteByte('\n')
	}
	p.lines.WriteString(line)
}

var (
	pointerDecode = strings.NewReplacer("~1", "/", "~0", "~")
	fieldName     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]*$`)
	arrayIndex    = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

func childPath(path, key string) string {
	switch {
	case fieldName.MatchString(key):
		if path == "" {
			return key
		}
		return path + "." + key
	case arrayIndex.MatchString(key):
		return path + "[" + key + "]"
	default:
		return path + "[" + strconv.Quote(key) + "]"
	}
}

func displayPath(pointer string) string {
	if pointer == "" {
		return "(root)"
	}
	var path strings.Builder
	for part := range strings.SplitSeq(strings.TrimPrefix(pointer, "/"), "/") {
		key := pointerDecode.Replace(part)
		if path.Len() > 0 && fieldName.MatchString(key) {
			path.WriteByte('.')
		}
		path.WriteString(childPath("", key))
	}
	return path.String()
}

func (p *preview) fields(path string, old, next map[string]any, depth int) {
	keys := slices.AppendSeq(slices.Collect(maps.Keys(next)), maps.Keys(old))
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		if p.truncated {
			return
		}
		before, existed := old[key]
		after, present := next[key]
		p.field(childPath(path, key), before, existed, after, present, depth)
	}
}

func (p *preview) field(path string, before any, existed bool, after any, present bool, depth int) {
	if !p.patch && existed && present && reflect.DeepEqual(before, after) {
		return
	}
	a, aMap := before.(map[string]any)
	b, bMap := after.(map[string]any)
	if depth < 32 && bMap && (aMap || (!existed && len(b) > 0)) {
		p.fields(path, a, b, depth+1)
		return
	}
	// Strategic patches can merge lists by key; only compare PUT lists by index.
	oldList, oldOK := before.([]any)
	newList, newOK := after.([]any)
	if depth < 32 && oldOK && newOK {
		for i := range max(len(oldList), len(newList)) {
			if p.truncated {
				return
			}
			var prev, next any
			if i < len(oldList) {
				prev = oldList[i]
			}
			if i < len(newList) {
				next = newList[i]
			}
			p.field(childPath(path, strconv.Itoa(i)), prev, i < len(oldList), next, i < len(newList), depth+1)
		}
		return
	}
	switch {
	case !present:
		p.add("- " + path + ": " + jsonValue(before))
	case p.patch && after == nil:
		p.add("- " + path)
	case p.patch:
		p.add("~ " + path + ": " + jsonValue(after))
	case !existed:
		p.add("+ " + path + ": " + jsonValue(after))
	default:
		p.add("~ " + path + ": " + jsonValue(before) + " → " + jsonValue(after))
	}
}

// Inputs are decoded JSON. Keep string quotes and distinguish null from absent.
func jsonValue(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func jsonPatchPreview(body []byte) *jit.RequestPreview {
	var ops []struct {
		Op, Path, From string
		Value          json.RawMessage
	}
	unavailable := textPreview("Preview unavailable")
	if json.Unmarshal(body, &ops) != nil || ops == nil {
		return unavailable
	}
	var p preview
	for _, op := range ops {
		path := displayPath(op.Path)
		if (op.Op == "add" || op.Op == "replace" || op.Op == "test") && op.Value == nil {
			return unavailable
		}
		switch op.Op {
		case "add":
			p.add("+ " + path + ": " + jsonValue(op.Value))
		case "replace":
			p.add("~ " + path + ": " + jsonValue(op.Value))
		case "test":
			p.add("test " + path + " == " + jsonValue(op.Value))
		case "remove":
			p.add("- " + path)
		case "move", "copy":
			p.add(op.Op + " " + displayPath(op.From) + " → " + path)
		default:
			return unavailable
		}
		if p.truncated {
			break
		}
	}
	return p.result()
}
