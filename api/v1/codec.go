package apiv1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// MaxDocumentBytes is the hard limit for one policy document.
// See docs/DESIGN.md §4.3.
const MaxDocumentBytes = 1 << 20

// ErrEmptyDocument 表示输入为空。
var ErrEmptyDocument = errors.New("apiv1: empty document")

// ErrDocumentTooLarge 表示策略 JSON 超过 1 MiB。
var ErrDocumentTooLarge = errors.New("apiv1: document too large")

// DecodeDocument 解码一份策略文档。
//
// 语义校验不在这里做；调用方应把结果交给 policy.Validate/Compile。
// 解码阶段拒绝超过 1 MiB 的输入、重复键和尾随数据，保证后续 canonical
// 哈希不会因 JSON 写法不同而漂移。
func DecodeDocument(data []byte) (Document, error) {
	if len(data) == 0 {
		return Document{}, ErrEmptyDocument
	}
	if len(data) > MaxDocumentBytes {
		return Document{}, fmt.Errorf("%w: %d > %d bytes", ErrDocumentTooLarge, len(data), MaxDocumentBytes)
	}
	if err := rejectDuplicateKeys(data); err != nil {
		return Document{}, fmt.Errorf("apiv1: decode document: %w", err)
	}
	var doc Document
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return Document{}, fmt.Errorf("apiv1: decode document: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return Document{}, errors.New("apiv1: decode document: trailing JSON value")
		}
		return Document{}, fmt.Errorf("apiv1: decode document: %w", err)
	}
	return doc, nil
}

// EncodeDocument 编码一份策略文档为 canonical JSON。
func EncodeDocument(doc Document) ([]byte, error) {
	data, err := CanonicalDocument(doc)
	if err != nil {
		return nil, fmt.Errorf("apiv1: encode document: %w", err)
	}
	return data, nil
}

// rejectDuplicateKeys walks the JSON token stream and rejects duplicate object
// keys. encoding/json silently keeps the last duplicate, which would let two
// different wire documents hash to the same normalized policy.
func rejectDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := walkJSONValue(dec); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON value")
		}
		return err
	}
	return nil
}

func walkJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("object key is %T, want string", keyToken)
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("duplicate object key %q", key)
			}
			seen[key] = struct{}{}
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token() // '}'
		return err
	case '[':
		for dec.More() {
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token() // ']'
		return err
	default:
		return fmt.Errorf("unexpected delimiter %q", delim)
	}
}
