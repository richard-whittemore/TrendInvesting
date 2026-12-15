package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// ErrTrailingData is what DecodeStrict returns when anything but white space
// follows the one JSON value.
var ErrTrailingData = errors.New("trailing data after the JSON value")

// DecodeStrict decodes raw, exactly one JSON value, into v, failing closed
// on input it does not know (ADR 0015). It refuses a field v does not
// declare, so a misspelt key never decodes as a zero value, and anything but
// white space after the value (ErrTrailingData). Other errors are
// encoding/json's own, io.EOF when raw holds no value; the caller adds its
// package's prefix. On ErrTrailingData v holds the first value, which serves
// only to name the refused record.
//
// The end is proved by the decoder reaching io.EOF. Decoder.More would not
// prove it: it is false before a stray closing brace or bracket too.
func DecodeStrict(raw []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return ErrTrailingData
	}
	return nil
}
