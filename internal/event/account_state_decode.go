package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
	"time"
)

// stateTimestamp checks RFC 3339 widths, decimal point, precision and offset
// before time.Time can normalize them (ADR 0030 §4). Go checks the calendar.
var stateTimestamp = regexp.MustCompile(`^"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])"$`)

// DecodeAccountState reads exactly one complete v1 decision (ADR 0030 §§2, 4,
// 8). Dispatch precedes parsing even without an envelope. A failed read
// returns no state, including when only the trailing bytes are bad.
func DecodeAccountState(raw []byte, schemaVersion uint32) (AccountStatePayload, error) {
	if schemaVersion != AccountStateSchemaVersion {
		return AccountStatePayload{}, fmt.Errorf("unsupported account state schema version %d", schemaVersion)
	}
	var p AccountStatePayload
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := readStateValue(d, reflect.ValueOf(&p).Elem(), "account state", false); err != nil {
		return AccountStatePayload{}, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return AccountStatePayload{}, ErrTrailingData
	}
	if err := p.Validate(); err != nil {
		return AccountStatePayload{}, err
	}
	return p, nil
}

// readStateValue follows only the declared type depth, as checkExactKeys
// does. V1 also requires presence and distinguishes null from zero at each
// path (ADR 0030 §2). Only pointers admit null, except that an inapplicable
// branch or list (omitzero) must be absent altogether.
func readStateValue(d *json.Decoder, v reflect.Value, path string, conditional bool) error {
	t := v.Type()
	nullable := t.Kind() == reflect.Pointer
	if nullable {
		t = t.Elem()
	}
	if t == reflect.TypeFor[time.Time]() || (t.Kind() != reflect.Struct && t.Kind() != reflect.Slice) {
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if !nullable && bytes.Equal(raw, []byte("null")) {
			return fmt.Errorf("%s cannot be null", path)
		}
		if err := refuseRewrittenText(raw); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if t == reflect.TypeFor[time.Time]() && !bytes.Equal(raw, []byte("null")) && !stateTimestamp.Match(raw) {
			return fmt.Errorf("%s: expected an RFC 3339 timestamp with at most nanosecond precision", path)
		}
		if err := json.Unmarshal(raw, v.Addr().Interface()); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		return nil
	}
	token, err := d.Token()
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if token == nil && nullable && !conditional {
		return nil
	}
	if nullable {
		v.Set(reflect.New(t))
		v = v.Elem()
	}
	if t.Kind() == reflect.Struct {
		if token != json.Delim('{') {
			return fmt.Errorf("%s must be an object", path)
		}
		if err := readStateFields(d, v, path); err != nil {
			return err
		}
	} else {
		if token != json.Delim('[') {
			return fmt.Errorf("%s must be a list", path)
		}
		v.Set(reflect.MakeSlice(t, 0, 0))
		for d.More() {
			item := reflect.New(t.Elem()).Elem()
			if err := readStateValue(d, item, fmt.Sprintf("%s[%d]", path, v.Len()), false); err != nil {
				return err
			}
			v.Set(reflect.Append(v, item))
		}
	}
	if _, err := d.Token(); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// readStateFields consumes each exact key at most once before assigning
// its value. Missing fields are reported in declaration order (ADR 0030 §4).
func readStateFields(d *json.Decoder, v reflect.Value, path string) error {
	t := v.Type()
	fields := make(map[string]int, t.NumField())
	for i := range t.NumField() {
		key, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		fields[key] = i
	}
	for d.More() {
		tok, err := d.Token()
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		key := tok.(string)
		i, ok := fields[key]
		if !ok {
			return fmt.Errorf("%s.%s: unknown or repeated key", path, key)
		}
		delete(fields, key)
		_, _, conditional := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if err := readStateValue(d, v.Field(i), path+"."+key, conditional); err != nil {
			return err
		}
	}
	for i := range t.NumField() {
		key, _, conditional := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if _, missing := fields[key]; missing && !conditional {
			return fmt.Errorf("%s.%s is required", path, key)
		}
	}
	return nil
}
