package telegram

import (
	"html"
	"regexp"
	"strconv"
	"strings"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

var (
	pointerDecode = strings.NewReplacer("~1", "/", "~0", "~")
	fieldName     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]*$`)
	arrayIndex    = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

func displayPath(pointer string) string {
	if pointer == "" {
		return "(root)"
	}
	var path strings.Builder
	for part := range strings.SplitSeq(strings.TrimPrefix(pointer, "/"), "/") {
		key := pointerDecode.Replace(part)
		switch {
		case fieldName.MatchString(key):
			if path.Len() > 0 {
				path.WriteByte('.')
			}
			path.WriteString(key)
		case arrayIndex.MatchString(key):
			path.WriteString("[" + key + "]")
		default:
			path.WriteString("[" + strconv.Quote(key) + "]")
		}
	}
	return path.String()
}

func changeLine(c jit.FieldChange) string {
	path := displayPath(c.Path)
	switch c.Op {
	case "add":
		return "+ " + path + ": " + c.After
	case "remove":
		if c.Before == "" {
			return "- " + path
		}
		return "- " + path + ": " + c.Before
	case "change":
		return "~ " + path + ": " + c.Before + " → " + c.After
	case "patch", "replace":
		return "~ " + path + ": " + c.After
	case "test":
		return "test " + path + " == " + c.After
	case "copy", "move":
		return c.Op + " " + displayPath(c.From) + " → " + path
	default:
		return "Unknown operation"
	}
}

// Budget escaped bytes conservatively; never cut a path or value mid-line.
func renderPreview(diff *jit.EditDiff, budget int) string {
	if diff == nil {
		return ""
	}
	const omitted = "… more changes not shown"
	const end = "</code></pre>"
	start := "\n\n<b>Requested edits</b>\n<pre><code class=\"language-diff\">"
	var lines []string
	switch diff.Notice {
	case "Hidden":
		return "\n\n<i>Secret changes hidden</i>"
	case "Unavailable":
		return "\n\n<i>Preview unavailable</i>"
	case "Apply":
		lines = append(lines, "Apply: omitted fields may also change")
	}
	for _, change := range diff.Changes {
		lines = append(lines, changeLine(change))
	}
	if diff.Truncated {
		lines = append(lines, omitted)
	}
	if len(lines) == 0 {
		return "\n\n<i>No field changes detected</i>"
	}
	text := html.EscapeString(strings.Join(lines, "\n"))
	budget -= len(start) + len(end)
	if len(text) > budget {
		if budget < len(omitted) {
			return ""
		}
		cut := strings.LastIndexByte(text[:budget-len(omitted)], '\n')
		text = text[:cut+1] + omitted
	}
	return start + text + end
}
