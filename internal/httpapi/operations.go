package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// Operations are the handlers of docs/openapi.yml's operations, as the
// generated Register functions hand them over. The daemon tells its paths apart
// itself, since what is not there yet or not allowed is answered before an
// operation is reached, and in the daemon's own words.
type Operations map[string]http.Handler

// Handle takes the operation of pattern.
func (o Operations) Handle(pattern string, handler http.Handler) { o[pattern] = handler }

// Serve answers op; path are its path parameters, name and value in turn.
func (o Operations) Serve(w http.ResponseWriter, r *http.Request, op apicall.Operation, path ...string) {
	for i := 0; i+1 < len(path); i += 2 {
		r.SetPathValue(path[i], path[i+1])
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	o[op.Pattern].ServeHTTP(w, r)
}

// Wire is how the daemon writes answers: an answer ends with its JSON.
var Wire = apicall.Options{NoNewline: true}

// ErrTooLarge is a body of more than DefaultMaxBodyBytes.
var ErrTooLarge = errors.New("Request body too large")

// Object reads the members of a call's JSON body, whose Body function read is;
// none is one without members. An error is ErrTooLarge, ErrNoObject or what
// kept the body from being read.
func Object(read func(limit int64) (json.RawMessage, error)) (map[string]json.RawMessage, error) {
	raw, err := read(DefaultMaxBodyBytes)
	return members(raw, err)
}

// OptionalObject is Object for a body the document does not require.
func OptionalObject(read func(limit int64) (*json.RawMessage, error)) (map[string]json.RawMessage, error) {
	raw, err := read(DefaultMaxBodyBytes)
	if raw == nil {
		return members(nil, err)
	}
	return members(*raw, err)
}

// ErrNoObject is a body that is no JSON object.
var ErrNoObject = errors.New("Expected a JSON body")

func members(raw json.RawMessage, err error) (map[string]json.RawMessage, error) {
	var tooLarge *http.MaxBytesError
	var syntax *json.SyntaxError
	switch {
	case errors.Is(err, io.EOF), err == nil && raw == nil:
		return map[string]json.RawMessage{}, nil
	case errors.As(err, &tooLarge):
		return nil, ErrTooLarge
	case errors.As(err, &syntax):
		return nil, ErrNoObject
	case err != nil:
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, ErrNoObject
	}
	return obj, nil
}
