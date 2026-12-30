package telegram

import (
	"html"
	"strings"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

// Budget escaped bytes conservatively; never cut a path or value mid-line.
func renderPreview(p *jit.RequestPreview, budget int) string {
	if p == nil {
		return ""
	}
	const omitted = "… preview truncated"
	const end = "</code></pre>"
	start := "\n\n<pre><code>"
	if p.Format == "diff" || p.Format == "yaml" {
		start = "\n\n<pre><code class=\"language-" + p.Format + "\">"
	}
	text := html.EscapeString(p.Content)
	budget -= len(start) + len(end)
	if p.Truncated || len(text) > budget {
		if budget < len(omitted) {
			return ""
		}
		if len(text)+1+len(omitted) > budget {
			cut := strings.LastIndexByte(text[:budget-len(omitted)], '\n')
			text = text[:cut+1]
		} else if text != "" {
			text += "\n"
		}
		text += omitted
	}
	return start + text + end
}
