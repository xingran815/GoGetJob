// Package util holds small helpers that several packages need and that
// depend on nothing else in this module, so any package may import util
// without an import cycle.
package util

import "encoding/json"

// A list column (jobs.departments, jobs.offices) is a TEXT column that
// holds a JSON array. EncodeList writes it, DecodeList reads it; keeping
// both here means writer and reader can never disagree on the format.
//
//	Go                              column
//	["Example City" "Other City"] ⇄ `["Example City","Other City"]`
//	nil                           → `[]`
//	nil                           ← ""  (a NULL column read with COALESCE)

// EncodeList turns a list into the text of a list column. A nil slice
// becomes "[]", not "null", so "no items" is stored one way only.
func EncodeList(items []string) (string, error) {
	if items == nil {
		items = []string{}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// DecodeList turns the text of a list column back into a list. An empty
// text (a NULL column read with COALESCE) is no items, not an error. Text
// that is not a JSON array of strings is an error, and the list is nil.
func DecodeList(column string) ([]string, error) {
	if column == "" {
		return nil, nil
	}
	var items []string
	if err := json.Unmarshal([]byte(column), &items); err != nil {
		return nil, err
	}
	return items, nil
}
