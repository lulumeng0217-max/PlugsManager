package browser_test

import (
	"encoding/json"
	"testing"

	"github.com/lulumeng0217-max/PlugsManager/plugins/browser/internal/browser"
)

func TestValidateJSONSchema(t *testing.T) {
	schema := json.RawMessage(`{
      "type":"object",
      "properties":{
        "title":{"type":"string"},
        "items":{
          "type":"array",
          "minItems":1,
          "items":{
            "type":"object",
            "properties":{"name":{"type":"string"},"price":{"type":"number"}},
            "required":["name"],
            "additionalProperties":false
          }
        }
      },
      "required":["title","items"],
      "additionalProperties":false
    }`)

	valid := json.RawMessage(`{"title":"List","items":[{"name":"A","price":1.5}]}`)
	if err := browser.ValidateJSONSchema(schema, valid); err != nil {
		t.Fatalf("valid data rejected: %v", err)
	}

	cases := map[string]json.RawMessage{
		"missing required": json.RawMessage(`{"title":"List"}`),
		"wrong type":       json.RawMessage(`{"title":1,"items":[{"name":"A"}]}`),
		"bad item":         json.RawMessage(`{"title":"List","items":[{"price":1}]}`),
		"extra property":   json.RawMessage(`{"title":"List","items":[{"name":"A"}],"x":1}`),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if err := browser.ValidateJSONSchema(schema, data); err == nil {
				t.Fatalf("invalid data accepted: %s", data)
			}
		})
	}
}

func TestValidateJSONSchemaEmptySchema(t *testing.T) {
	if err := browser.ValidateJSONSchema(nil, json.RawMessage(`{"a":1}`)); err != nil {
		t.Fatalf("nil schema should skip validation: %v", err)
	}
}
