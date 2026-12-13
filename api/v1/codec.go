package apiv1

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrEmptyDocument 表示输入为空。
var ErrEmptyDocument = errors.New("apiv1: empty document")

// DecodeDocument 解码一份策略文档。
//
// 语义校验不在这里做；调用方应把结果交给 policy.Validate/Compile。
// TODO(W-10): 增加 1 MiB 上限、重复键检测与 canonical 归一化。
func DecodeDocument(data []byte) (Document, error) {
	if len(data) == 0 {
		return Document{}, ErrEmptyDocument
	}
	var doc Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return Document{}, fmt.Errorf("apiv1: decode document: %w", err)
	}
	return doc, nil
}

// EncodeDocument 编码一份策略文档。
//
// TODO(W-10): 改为 RFC 8785（JCS）等价 canonical JSON，供哈希与 golden 使用。
func EncodeDocument(doc Document) ([]byte, error) {
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("apiv1: encode document: %w", err)
	}
	return data, nil
}
