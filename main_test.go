package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// NDJSON 顶层字段 / options 白名单校验。
func TestValidateServeRequest(t *testing.T) {
	ok := map[string]json.RawMessage{"op": json.RawMessage(`"list"`)}
	if msg := validateServeRequest(ok); msg != "" {
		t.Fatalf("valid request rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "data": json.RawMessage(`"abc"`)}); !strings.Contains(msg, "内联二进制") {
		t.Fatalf("binary field not rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "evil": json.RawMessage(`1`)}); !strings.Contains(msg, "unknown field") {
		t.Fatalf("unknown field not rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "options": json.RawMessage(`{"foo":1}`)}); !strings.Contains(msg, "unknown option") {
		t.Fatalf("unknown option not rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "options": json.RawMessage(`{"dir":"/tmp","connections":4}`)}); msg != "" {
		t.Fatalf("valid options rejected: %s", msg)
	}
}
