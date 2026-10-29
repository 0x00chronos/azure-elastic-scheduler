package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
)

func loadScalePlan(path string) (azurevm.ScalePlan, error) {
	var p azurevm.ScalePlan
	f, err := os.Open(path)
	if err != nil {
		return p, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return p, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16*1024*1024 {
		return p, errors.New("scale plan must be a regular JSON file no larger than 16 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(f, 16*1024*1024+1))
	if err != nil {
		return p, err
	}
	if len(data) > 16*1024*1024 || !utf8.Valid(data) {
		return p, errors.New("scale plan exceeds size bound or is not valid UTF-8")
	}
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.UseNumber()
	budget := 200000
	if err := strictJSONValue(strict, 0, &budget); err != nil {
		return p, err
	}
	if _, err := strict.Token(); err != io.EOF {
		return p, errors.New("scale plan must contain exactly one JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, errors.New("invalid scale plan JSON type or unknown fields")
	}
	return p, p.ValidateDigest()
}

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
