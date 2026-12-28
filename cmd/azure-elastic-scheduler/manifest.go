package main

import (
	"encoding/json"
	"errors"
	"strings"
)

// encoding/json normally accepts duplicate and case-insensitive object keys.
// A human-reviewed destructive manifest must have one unambiguous spelling.
func strictJSONValue(dec *json.Decoder, depth int, budget *int) error {
	*budget = *budget - 1
	if depth > 100 || *budget < 0 {
		return errors.New("scale JSON nesting/work limit exceeded")
	}
	token, err := dec.Token()
	if err != nil {
		return errors.New("invalid scale plan JSON")
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		keys := map[string]bool{}
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return errors.New("invalid scale plan object")
			}
			key, ok := keyToken.(string)
			if !ok || key != strings.ToLower(key) || !canonicalJSONKey(key) || keys[key] {
				return errors.New("scale plan has duplicate or noncanonical case-variant keys")
			}
			keys[key] = true
			if err := strictJSONValue(dec, depth+1, budget); err != nil {
				return err
			}
		}
		close, err := dec.Token()
		if err != nil || close != json.Delim('}') {
			return errors.New("invalid scale plan object ending")
		}
	case '[':
		for dec.More() {
			if err := strictJSONValue(dec, depth+1, budget); err != nil {
				return err
			}
		}
		close, err := dec.Token()
		if err != nil || close != json.Delim(']') {
			return errors.New("invalid scale plan array ending")
		}
	default:
		return errors.New("invalid scale plan structure")
	}
	return nil
}

func canonicalJSONKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}
