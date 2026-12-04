package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// orderedJSONValue is a parsed JSON value that keeps object keys in the order
// the app wrote them, so a record's text comes out in the same order every run.
type orderedJSONValue struct {
	kind         orderedJSONKind
	stringValue  string
	otherLiteral string
	objectKeys   []string
	objectValues []*orderedJSONValue
	arrayItems   []*orderedJSONValue
}

type orderedJSONKind int

const (
	orderedJSONOther orderedJSONKind = iota
	orderedJSONString
	orderedJSONObject
	orderedJSONArray
)

func parseOrderedJSON(data []byte) (*orderedJSONValue, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return parseOrderedJSONValue(decoder)
}

func parseOrderedJSONValue(decoder *json.Decoder) (*orderedJSONValue, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch typed := token.(type) {
	case json.Delim:
		switch typed {
		case '{':
			value := &orderedJSONValue{kind: orderedJSONObject}
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, fmt.Errorf("object key is not a string")
				}
				child, err := parseOrderedJSONValue(decoder)
				if err != nil {
					return nil, err
				}
				value.objectKeys = append(value.objectKeys, key)
				value.objectValues = append(value.objectValues, child)
			}
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			return value, nil
		case '[':
			value := &orderedJSONValue{kind: orderedJSONArray}
			for decoder.More() {
				child, err := parseOrderedJSONValue(decoder)
				if err != nil {
					return nil, err
				}
				value.arrayItems = append(value.arrayItems, child)
			}
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			return value, nil
		}
		return nil, fmt.Errorf("unexpected delimiter %q", typed)
	case string:
		return &orderedJSONValue{kind: orderedJSONString, stringValue: typed}, nil
	case nil:
		return &orderedJSONValue{kind: orderedJSONOther, otherLiteral: "null"}, nil
	default:
		return &orderedJSONValue{kind: orderedJSONOther, otherLiteral: fmt.Sprint(typed)}, nil
	}
}

// field returns the value under key, or nil when value is not an object or has no such key.
func (value *orderedJSONValue) field(key string) *orderedJSONValue {
	if value == nil || value.kind != orderedJSONObject {
		return nil
	}
	for index, objectKey := range value.objectKeys {
		if objectKey == key {
			return value.objectValues[index]
		}
	}
	return nil
}

// fieldString returns the string under key, or "" when there is none.
func (value *orderedJSONValue) fieldString(key string) string {
	child := value.field(key)
	if child == nil || child.kind != orderedJSONString {
		return ""
	}
	return child.stringValue
}

func (value *orderedJSONValue) isObject() bool {
	return value != nil && value.kind == orderedJSONObject
}

// withoutKeys returns a shallow copy of an object without the named keys.
func (value *orderedJSONValue) withoutKeys(keys map[string]bool) *orderedJSONValue {
	copied := &orderedJSONValue{kind: orderedJSONObject}
	for index, key := range value.objectKeys {
		if keys[key] {
			continue
		}
		copied.objectKeys = append(copied.objectKeys, key)
		copied.objectValues = append(copied.objectValues, value.objectValues[index])
	}
	return copied
}

// compactJSONText writes value back as compact JSON, for a tool input that is not a string.
func (value *orderedJSONValue) compactJSONText() string {
	var builder strings.Builder
	value.writeCompactJSON(&builder)
	return builder.String()
}

func (value *orderedJSONValue) writeCompactJSON(builder *strings.Builder) {
	switch value.kind {
	case orderedJSONString:
		encoded, _ := json.Marshal(value.stringValue)
		builder.Write(encoded)
	case orderedJSONObject:
		builder.WriteByte('{')
		for index, key := range value.objectKeys {
			if index > 0 {
				builder.WriteByte(',')
			}
			encoded, _ := json.Marshal(key)
			builder.Write(encoded)
			builder.WriteByte(':')
			value.objectValues[index].writeCompactJSON(builder)
		}
		builder.WriteByte('}')
	case orderedJSONArray:
		builder.WriteByte('[')
		for index, item := range value.arrayItems {
			if index > 0 {
				builder.WriteByte(',')
			}
			item.writeCompactJSON(builder)
		}
		builder.WriteByte(']')
	default:
		builder.WriteString(value.otherLiteral)
	}
}
