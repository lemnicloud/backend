package platform

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"

	"angelcloud/backend/internal/apiformat"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
)

// The API speaks JSON. A client may send a YAML or TOON body, named by Content-Type, and
// may ask for YAML or TOON responses with Accept. This middleware translates at the edge:
// handlers, PocketBase, record rules, and activity only ever see JSON.

// apiFormatPriority runs before authentication, so its errors are translated too.
const apiFormatPriority = apis.DefaultLoadAuthTokenMiddlewarePriority - 5

// maxFormattedBody bounds bodies the middleware buffers in either direction.
const maxFormattedBody = 32 << 20

func bindAPIFormats(se *core.ServeEvent) {
	se.Router.Bind(&hook.Handler[*core.RequestEvent]{Id: "apiFormats", Priority: apiFormatPriority, Func: apiFormats})
}

func apiFormats(e *core.RequestEvent) error {
	if !strings.HasPrefix(e.Request.URL.Path, "/api/") {
		return e.Next()
	}
	e.Response.Header().Add("Vary", "Accept")
	if format, ok := apiformat.FromMediaType(e.Request.Header.Get("Content-Type")); ok && format != apiformat.JSON && e.Request.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(e.Request.Body, maxFormattedBody+1))
		if err != nil || len(raw) > maxFormattedBody {
			return e.BadRequestError("The request body is too large or unreadable.", nil)
		}
		converted, err := apiformat.Decode(raw, format)
		if err != nil {
			return e.BadRequestError("The request body is not valid "+strings.ToUpper(string(format))+".", nil)
		}
		e.Request.Body = io.NopCloser(bytes.NewReader(converted))
		e.Request.ContentLength = int64(len(converted))
		e.Request.Header.Set("Content-Type", "application/json")
		e.Request.Header.Set("Content-Length", strconv.Itoa(len(converted)))
	}
	format := apiformat.Negotiate(e.Request.Header.Get("Accept"))
	if format == apiformat.JSON {
		return e.Next()
	}
	writer := &formatWriter{ResponseWriter: e.Response, format: format}
	original := e.Response
	e.Response = writer
	err := e.Next()
	if err != nil {
		// PocketBase writes errors to the original writer, which would skip translation.
		router.ErrorHandler(writer, e.Request, err)
	}
	e.Response = original
	return writer.finish()
}

// formatWriter buffers a JSON response and writes it in the requested format. Any other
// response, such as a file, a build log, or an event stream, passes through unchanged.
type formatWriter struct {
	http.ResponseWriter
	format  apiformat.Format
	status  int
	buffer  bool
	decided bool
	written bool
	body    bytes.Buffer
}

func (w *formatWriter) WriteHeader(status int) {
	if w.decided {
		return
	}
	w.decided, w.status = true, status
	contentType := w.Header().Get("Content-Type")
	if format, ok := apiformat.FromMediaType(contentType); ok && format == apiformat.JSON &&
		status != http.StatusNoContent && status != http.StatusNotModified {
		w.buffer = true
		return
	}
	w.written = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *formatWriter) Write(p []byte) (int, error) {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if !w.buffer {
		return w.ResponseWriter.Write(p)
	}
	if w.body.Len()+len(p) > maxFormattedBody {
		// Too large to translate: send what was buffered as JSON and stream the rest.
		w.flushJSON()
		return w.ResponseWriter.Write(p)
	}
	return w.body.Write(p)
}

func (w *formatWriter) flushJSON() {
	w.buffer, w.written = false, true
	w.ResponseWriter.WriteHeader(w.status)
	w.ResponseWriter.Write(w.body.Bytes())
	w.body.Reset()
}

// finish writes a buffered JSON response in the requested format.
func (w *formatWriter) finish() error {
	if !w.buffer {
		return nil
	}
	converted, err := apiformat.Encode(w.body.Bytes(), w.format)
	if err != nil {
		w.flushJSON()
		return nil
	}
	w.Header().Set("Content-Type", w.format.MediaType())
	w.Header().Del("Content-Length")
	w.written = true
	w.ResponseWriter.WriteHeader(w.status)
	_, err = w.ResponseWriter.Write(converted)
	return err
}

func (w *formatWriter) Flush() {
	if !w.buffer {
		http.NewResponseController(w.ResponseWriter).Flush()
	}
}

func (w *formatWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Written and Status let PocketBase's error handler and request log see the response.
func (w *formatWriter) Written() bool { return w.written || w.buffer }

func (w *formatWriter) Status() int { return w.status }
