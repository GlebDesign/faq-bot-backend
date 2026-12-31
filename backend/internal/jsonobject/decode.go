package jsonobject

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
)

func Decode(dec *json.Decoder, allowed ...string) map[string]json.RawMessage {
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] != nil || (len(allowed) != 0 && !slices.Contains(allowed, key)) {
			return nil
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil
		}
		fields[key] = value
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return nil
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil
	}
	return fields
}
