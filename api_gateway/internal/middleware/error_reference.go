package middleware

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
)

// ReferenceServerErrors adds the request ID, which the logs also carry, to
// every JSON object answered with a 5xx status. GraphQL and JSON-RPC envelopes
// have their own place for it and are left alone.
func ReferenceServerErrors() gin.HandlerFunc {
	return func(c *gin.Context) {
		if id := ctxkeys.GetRequestID(c.Request.Context()); id != "" {
			c.Writer = &errorReferenceWriter{ResponseWriter: c.Writer, requestID: id}
		}
		c.Next()
	}
}

type errorReferenceWriter struct {
	gin.ResponseWriter
	requestID string
	started   bool
}

func (w *errorReferenceWriter) Write(body []byte) (int, error) {
	first := !w.started
	w.started = true
	if !first || w.Status() < http.StatusInternalServerError || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		return w.ResponseWriter.Write(body)
	}
	referenced, ok := withRequestID(body, w.requestID)
	if !ok {
		return w.ResponseWriter.Write(body)
	}
	w.Header().Del("Content-Length")
	if _, err := w.ResponseWriter.Write(referenced); err != nil {
		return 0, err
	}
	return len(body), nil
}

func (w *errorReferenceWriter) WriteString(body string) (int, error) {
	return w.Write([]byte(body))
}

// withRequestID adds request_id to a complete JSON object without changing its
// other fields.
func withRequestID(body []byte, requestID string) ([]byte, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, false
	}
	for _, present := range []string{"request_id", "errors", "jsonrpc"} {
		if _, ok := fields[present]; ok {
			return nil, false
		}
	}
	encoded, err := json.Marshal(requestID)
	if err != nil {
		return nil, false
	}
	end := bytes.LastIndexByte(body, '}')
	separator := ","
	if len(fields) == 0 {
		separator = ""
	}
	return append(append(append([]byte{}, body[:end]...), separator+`"request_id":`+string(encoded)...), body[end:]...), true
}
