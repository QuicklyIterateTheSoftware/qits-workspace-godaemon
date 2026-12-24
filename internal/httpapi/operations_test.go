package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

func TestOperations(t *testing.T) {
	ops := Operations{}
	op := apicall.Operation{ID: "say", Pattern: "GET /say/{word}"}
	ops.Handle(op.Pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.PathValue("word")) }))
	rec := httptest.NewRecorder()
	ops.Serve(rec, httptest.NewRequest("GET", "/", nil), op, "word", "a/b")
	if rec.Body.String() != "a/b" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(rec)
	}
}

func TestObject(t *testing.T) {
	read := func(body io.Reader, optional bool) (obj map[string]json.RawMessage, err error) {
		apicall.Handler(func(*http.Request, error) any { return nil }, func(_ context.Context, c apicall.Call) (apicall.Answer, error) {
			if optional {
				obj, err = OptionalObject(func(limit int64) (*json.RawMessage, error) { return apicall.OptionalBody[json.RawMessage](c, limit) })
			} else {
				obj, err = Object(func(limit int64) (json.RawMessage, error) { return apicall.Body[json.RawMessage](c, limit) })
			}
			return apicall.Empty(http.StatusNoContent), nil
		}).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", body))
		return obj, err
	}
	cut := errors.New("cut off")
	for _, optional := range []bool{false, true} {
		for _, c := range []struct {
			body io.Reader
			size int
			err  error
		}{
			{strings.NewReader(""), 0, nil}, {strings.NewReader("  "), 0, nil}, {strings.NewReader(`{"a":1}`), 1, nil},
			{strings.NewReader("null"), 0, ErrNoObject}, {strings.NewReader("[]"), 0, ErrNoObject}, {strings.NewReader("{"), 0, ErrNoObject},
			{strings.NewReader("{} x"), 0, ErrNoObject}, {strings.NewReader(strings.Repeat(" ", int(DefaultMaxBodyBytes)+1)), 0, ErrTooLarge},
			{iotest.ErrReader(cut), 0, cut},
		} {
			obj, err := read(c.body, optional)
			if len(obj) != c.size || !errors.Is(err, c.err) || (err == nil) != (obj != nil) {
				t.Errorf("optional %v: %v %v, want %d %v", optional, obj, err, c.size, c.err)
			}
		}
	}
}
