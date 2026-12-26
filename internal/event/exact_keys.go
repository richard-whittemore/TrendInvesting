package event

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// checkExactKeys refuses raw unless every JSON object in it, at every depth,
// spells each key exactly as the matching Go field's json tag names it and
// states each key once. encoding/json matches a key to a field without
// regard to case and keeps the last of a repeated key, while presence checks
// read a map keyed by exact spelling: a key stated twice, or in another
// case, could carry state those checks never read. Refusing both makes the
// checks and the decoder read the same keys (fail closed, ADR 0015). t is the
// Go type raw decodes into; pointers are followed, slices and arrays are
// walked element by element, structs other than time.Time are walked field
// by field, and any other value is skipped. noun names the record in the
// refusal ("the approval", "the approval acceptance"). A key that names no field in any case is left to the
// strict decoder, which refuses it as unknown, and which keys a schema
// version may state is left to the version checks.
func checkExactKeys(raw []byte, t reflect.Type, noun string) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return walkExactKeys(decoder, t, "", noun)
}

func walkExactKeys(decoder *json.Decoder, t reflect.Type, path, noun string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	// A value no struct field walks into (a scalar, a time, or one under a
	// key that names no field) is skipped whole, so the walk, and the path
	// it builds, is bounded by the record's type depth, not the input's.
	if (t.Kind() != reflect.Struct && t.Kind() != reflect.Slice && t.Kind() != reflect.Array) || t == reflect.TypeFor[time.Time]() {
		var skipped json.RawMessage
		return decoder.Decode(&skipped)
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return nil
	}
	switch delim {
	case '[':
		element := reflect.TypeFor[any]()
		if t.Kind() != reflect.Struct {
			element = t.Elem()
		}
		for index := 0; decoder.More(); index++ {
			if err := walkExactKeys(decoder, element, fmt.Sprintf("%s[%d]", path, index), noun); err != nil {
				return err
			}
		}
	case '{':
		fields := map[string]reflect.Type{}
		if t.Kind() == reflect.Struct {
			fields = jsonFields(t)
		}
		seen := map[string]bool{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, _ := keyToken.(string)
			name := strings.TrimPrefix(path+"."+key, ".")
			if seen[key] {
				return fmt.Errorf("%s states %s twice; every key is stated once", noun, name)
			}
			seen[key] = true
			fieldType, known := fields[key]
			if !known {
				for field := range fields {
					if strings.EqualFold(field, key) {
						return fmt.Errorf("%s states %s, not %s as its schema names it; every key is spelt exactly", noun, name, strings.TrimPrefix(path+"."+field, "."))
					}
				}
				fieldType = reflect.TypeFor[any]()
			}
			if err := walkExactKeys(decoder, fieldType, name, noun); err != nil {
				return err
			}
		}
	}
	_, err = decoder.Token() // the closing delimiter
	return err
}

// jsonFields names each exported field of struct t by its json tag, or by
// its Go name when it has none, as encoding/json names it. A field tagged
// "-" is left out. Embedded structs are not followed: no type walked here
// has one.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	fields := map[string]reflect.Type{}
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = field.Name
		}
		fields[name] = field.Type
	}
	return fields
}
