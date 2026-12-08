package browser

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// ValidateJSONSchema 用标准 JSON Schema 校验模型的结构化输出。
//
// 复杂抽取（嵌套对象、数组、enum、required）不能只靠提示词；
// 校验失败会回到 Generate 的修复循环，把错误位置告诉模型再试一次。
func ValidateJSONSchema(schema, data json.RawMessage) error {
	if len(schema) == 0 {
		return nil
	}
	if len(data) == 0 {
		return errors.New("empty JSON value")
	}
	compiled, err := compileJSONSchema(schema)
	if err != nil {
		return err
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if err := compiled.Validate(value); err != nil {
		return fmt.Errorf("JSON Schema mismatch: %w", err)
	}
	return nil
}

func compileJSONSchema(schema json.RawMessage) (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return nil, fmt.Errorf("invalid schema JSON: %w", err)
	}
	compiler := jsonschema.NewCompiler()
	const location = "mem://browser/schema.json"
	if err := compiler.AddResource(location, doc); err != nil {
		return nil, fmt.Errorf("load schema: %w", err)
	}
	compiled, err := compiler.Compile(location)
	if err != nil {
		return nil, fmt.Errorf("compile schema: %w", err)
	}
	return compiled, nil
}
