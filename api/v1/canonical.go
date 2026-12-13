package apiv1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
)

// CanonicalDocument returns the deterministic wire encoding used for policy
// hashes and golden files. Field order follows the JSON names, not the Go
// struct declaration order; arrays keep their order. See docs/DESIGN.md §4.5.
func CanonicalDocument(doc Document) ([]byte, error) { return CanonicalJSON(doc) }

// CanonicalJSON is a small RFC 8785-style canonical encoder for the subset of
// Go values used by cake-control: structs, maps with string keys, slices,
// pointers, strings, booleans and integers. Floats are rejected when they are
// NaN/Inf (they are not used by the policy model).
func CanonicalJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := writeCanonical(&b, reflect.ValueOf(v)); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func writeCanonical(b *bytes.Buffer, v reflect.Value) error {
	if !v.IsValid() {
		b.WriteString("null")
		return nil
	}
	for v.Kind() == reflect.Interface {
		if v.IsNil() {
			b.WriteString("null")
			return nil
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			b.WriteString("null")
			return nil
		}
		return writeCanonical(b, v.Elem())
	}
	if v.Type() == reflect.TypeOf(json.RawMessage(nil)) {
		if v.IsNil() {
			b.WriteString("null")
			return nil
		}
		raw := v.Bytes()
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return err
		}
		return writeCanonical(b, reflect.ValueOf(decoded))
	}

	switch v.Kind() {
	case reflect.Struct:
		return writeCanonicalStruct(b, v)
	case reflect.Map:
		return writeCanonicalMap(b, v)
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			b.WriteString("null")
			return nil
		}
		b.WriteByte('[')
		for i := 0; i < v.Len(); i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonical(b, v.Index(i)); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case reflect.String:
		appendCanonicalString(b, v.String())
	case reflect.Bool:
		if v.Bool() {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString(strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		b.WriteString(strconv.FormatUint(v.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("apiv1: canonical JSON: unsupported float %v", f)
		}
		b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
	default:
		return fmt.Errorf("apiv1: canonical JSON: unsupported kind %s", v.Kind())
	}
	return nil
}

func writeCanonicalStruct(b *bytes.Buffer, v reflect.Value) error {
	type field struct {
		name  string
		value reflect.Value
	}
	fields := make([]field, 0, v.NumField())
	t := v.Type()
	for i := 0; i < v.NumField(); i++ {
		sf := t.Field(i)
		if sf.PkgPath != "" {
			continue // unexported
		}
		tag := sf.Tag.Get("json")
		name := sf.Name
		omitempty := false
		if tag != "" {
			parts := bytes.Split([]byte(tag), []byte(","))
			if string(parts[0]) == "-" {
				continue
			}
			if len(parts[0]) > 0 {
				name = string(parts[0])
			}
			for _, opt := range parts[1:] {
				if string(opt) == "omitempty" {
					omitempty = true
				}
			}
		}
		fv := v.Field(i)
		if omitempty && isEmptyValue(fv) {
			continue
		}
		fields = append(fields, field{name: name, value: fv})
	}
	sort.Slice(fields, func(i, j int) bool { return fields[i].name < fields[j].name })

	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		appendCanonicalString(b, f.name)
		b.WriteByte(':')
		if err := writeCanonical(b, f.value); err != nil {
			return err
		}
	}
	b.WriteByte('}')
	return nil
}

func writeCanonicalMap(b *bytes.Buffer, v reflect.Value) error {
	if v.IsNil() {
		b.WriteString("null")
		return nil
	}
	keys := v.MapKeys()
	names := make([]string, 0, len(keys))
	values := make(map[string]reflect.Value, len(keys))
	for _, k := range keys {
		if k.Kind() != reflect.String {
			return fmt.Errorf("apiv1: canonical JSON: map key must be string, got %s", k.Kind())
		}
		name := k.String()
		names = append(names, name)
		values[name] = v.MapIndex(k)
	}
	sort.Strings(names)
	b.WriteByte('{')
	for i, name := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		appendCanonicalString(b, name)
		b.WriteByte(':')
		if err := writeCanonical(b, values[name]); err != nil {
			return err
		}
	}
	b.WriteByte('}')
	return nil
}

func appendCanonicalString(b *bytes.Buffer, s string) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	b.Write(bytes.TrimSuffix(tmp.Bytes(), []byte("\n")))
}

func isEmptyValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Interface, reflect.Pointer:
		return v.IsNil()
	}
	return false
}
