// Package enum turns the texts the daemon keeps into the values of the
// document's enums.
package enum

import "encoding/json"

// Of is the value of the document's enum that a kept text names. One the
// document lacks is no value, and an answer with it is a 500, not a word the
// document does not have.
func Of[E any, T ~string](parse func(string) (E, error), text T) E {
	e, _ := parse(string(text))
	return e
}

// JSON is v where the document has any JSON.
func JSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil { // v is made of what was read as JSON or is written as such
		return nil
	}
	return raw
}

// Text is a text where the document hands it on as it came; nil, which is left
// out, for none.
func Text(s string) json.RawMessage {
	if s == "" {
		return nil
	}
	return JSON(s)
}
