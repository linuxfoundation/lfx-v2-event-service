// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// fieldName is what a key must look like to be logged: a field name. A key
// that does not (a map keyed by a code, an email or an id) is shown as "?".
var fieldName = regexp.MustCompile(`^_?[A-Za-z]{1,40}$`)

const (
	shapeDepth = 3
	shapeKeys  = 40
)

// jsonShape describes a JSON value for a log, by its key names and the types
// of its values, never the values themselves: {id:string,method:{type:string}}.
func jsonShape(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "not json"
	}
	var b strings.Builder
	writeShape(&b, v, shapeDepth)
	return b.String()
}

func writeShape(b *strings.Builder, v any, depth int) {
	switch v := v.(type) {
	case map[string]any:
		if depth == 0 {
			b.WriteString("object")
			return
		}
		b.WriteByte('{')
		for i, k := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				b.WriteByte(',')
			}
			if i == shapeKeys {
				b.WriteString("...")
				break
			}
			name := k
			if !fieldName.MatchString(k) {
				name = "?"
			}
			b.WriteString(name + ":")
			writeShape(b, v[k], depth-1)
		}
		b.WriteByte('}')
	case []any:
		if depth == 0 || len(v) == 0 {
			b.WriteString("array")
			return
		}
		b.WriteByte('[')
		writeShape(b, v[0], depth-1)
		b.WriteByte(']')
	case string:
		b.WriteString("string")
	case float64:
		b.WriteString("number")
	case bool:
		b.WriteString("bool")
	default:
		b.WriteString("null")
	}
}
