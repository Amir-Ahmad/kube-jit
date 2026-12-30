package proxy

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/apiserver/pkg/endpoints/request"
)

func execPreview(q url.Values) string {
	container := q.Get("container")
	if container == "" {
		container = "(default)"
	}
	return fmt.Sprintf("Container: %+q\nCommand: %+q", container, q["command"])
}

// Only allow kubectl's WebSocket remote-command protocol on the exact pod
// endpoint. Never turn a generic API request into an upgraded connection.
func validExec(r *http.Request, info *request.RequestInfo, q url.Values) bool {
	if r.Method != http.MethodGet || r.ContentLength != 0 || info.Verb != "get" ||
		info.Namespace == "" || info.Name == "" || r.URL.Path != "/api/v1/namespaces/"+info.Namespace+"/pods/"+info.Name+"/exec" ||
		!strings.EqualFold(r.Header.Get("Connection"), "upgrade") || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" || r.Header.Get("Sec-WebSocket-Protocol") != remotecommand.StreamProtocolV5Name {
		return false
	}
	key, err := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
	if err != nil || len(key) != 16 {
		return false
	}
	for name, values := range q {
		if name != "command" && len(values) != 1 {
			return false
		}
		switch name {
		case "command", "container":
			for _, v := range values {
				if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
					return false
				}
			}
		case "stdin", "tty":
			if values[0] != "false" {
				return false
			}
		case "stdout", "stderr":
			if values[0] != "true" && values[0] != "false" {
				return false
			}
		default:
			return false
		}
	}
	// Never truncate an approval prompt or hide trailing arguments.
	return q.Get("command") != "" && (q.Get("stdout") == "true" || q.Get("stderr") == "true") && len(execPreview(q)) <= 1500
}

func execHeaders(dst, src http.Header) {
	dst.Set("Connection", "Upgrade")
	dst.Set("Upgrade", "websocket")
	dst.Set("Sec-WebSocket-Version", "13")
	dst.Set("Sec-WebSocket-Protocol", remotecommand.StreamProtocolV5Name)
	dst.Set("Sec-WebSocket-Key", src.Get("Sec-WebSocket-Key"))
}
