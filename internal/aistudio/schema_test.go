package aistudio

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"
)

// TestEncodeJSONSchema_NullFields 核对可选空值与数据空值的编码字段
func TestEncodeJSONSchema_NullFields(t *testing.T) {
	fields := []string{"format", "description", "nullable", "enum", "items", "properties", "required", "minItems", "maxItems", "minProperties", "maxProperties", "minimum", "maximum", "minLength", "maxLength", "pattern", "oneOf", "anyOf", "allOf", "not", "default"}
	for _, field := range fields {
		t.Run(field, func(t *testing.T) {
			wire, err := encodeJSONSchema(json.RawMessage(`{"type":"string","` + field + `":null}`))
			if err != nil || !reflect.DeepEqual(wire, []any{int64(1)}) {
				t.Fatalf("wire=%#v error=%v", wire, err)
			}
		})
	}
	wire, err := encodeJSONSchema(json.RawMessage(`{"type":"string","example":null}`))
	if err != nil || len(wire) <= 15 || !reflect.DeepEqual(wire[15], []any{int64(0)}) {
		t.Fatalf("null example wire=%#v error=%v", wire, err)
	}
}

// TestEncodeJSONSchema_NotVariants 核对禁止约束和排除值的实际语义
func TestEncodeJSONSchema_NotVariants(t *testing.T) {
	for _, raw := range []string{`{"type":"string","not":null}`, `{"type":"string","not":false}`} {
		wire, err := encodeJSONSchema(json.RawMessage(raw))
		if err != nil || !reflect.DeepEqual(wire, []any{int64(1)}) {
			t.Fatalf("schema=%s wire=%#v error=%v", raw, wire, err)
		}
	}
	for _, raw := range []string{`{"type":"string","not":true}`, `{"type":"string","not":{}}`, `{"type":"object","properties":{"deny":false},"required":["deny"]}`} {
		if wire, err := encodeResponseSchema(json.RawMessage(raw)); err == nil {
			t.Fatalf("forbidden schema=%s wire=%#v", raw, wire)
		}
	}
	if _, err := encodeResponseSchema(json.RawMessage(`{"type":"object","properties":{"deny":false}}`)); err != nil {
		t.Fatalf("optional false property: %v", err)
	}
	wire, err := encodeJSONSchema(json.RawMessage(`{"type":["string","null"],"not":{"type":"null"}}`))
	if err != nil || len(wire) <= 3 || wire[3] != false {
		t.Fatalf("not null wire=%#v error=%v", wire, err)
	}
	for _, raw := range []string{`{"type":"string","not":""}`, `{"type":"string","not":{"enum":[""]}}`} {
		wire, err := encodeJSONSchema(json.RawMessage(raw))
		if err != nil || len(wire) > 19 || len(wire) <= 12 || wire[12] != int64(1) {
			t.Fatalf("not empty schema=%s wire=%#v error=%v", raw, wire, err)
		}
	}
	for _, value := range []string{`"denied"`, `["a","b"]`, `["","a","b"]`} {
		wire, err := encodeJSONSchema(json.RawMessage(`{"type":"string","not":` + value + `}`))
		if err != nil || len(wire) <= 19 {
			t.Fatalf("not enum wire=%#v error=%v", wire, err)
		}
		excluded := wire[19].([]any)
		var expected []string
		if value[0] == '[' {
			_ = json.Unmarshal([]byte(value), &expected)
			expected = slices.DeleteFunc(expected, func(item string) bool { return item == "" })
		} else {
			var text string
			_ = json.Unmarshal([]byte(value), &text)
			expected = []string{text}
		}
		if len(excluded) <= 4 || !reflect.DeepEqual(excluded[4], expected) {
			t.Fatalf("excluded=%#v expected=%#v", excluded, expected)
		}
	}
}

// TestGeminiSchemaNotEmptyString 核对 not 排除空串只收紧空串：联合类型仍接受其余类型，带其他约束的排除不额外要求非空
func TestGeminiSchemaNotEmptyString(t *testing.T) {
	union, err := geminiSchema(json.RawMessage(`{"type":["integer","string"],"not":{"enum":["","reserved"]}}`))
	if err != nil || union["type"] == "STRING" || union["minLength"] != nil {
		t.Fatalf("联合类型被收窄为字符串 schema=%#v error=%v", union, err)
	}
	variants, _ := union["anyOf"].([]any)
	if !slices.ContainsFunc(variants, func(variant any) bool { return variant.(map[string]any)["type"] == "INTEGER" }) {
		t.Fatalf("联合类型缺少整数分支 anyOf=%#v", union["anyOf"])
	}
	pattern, err := geminiSchema(json.RawMessage(`{"type":"string","not":{"enum":["","reserved"],"pattern":"^reserved$"}}`))
	not, _ := pattern["not"].(map[string]any)
	if err != nil || pattern["minLength"] != nil || not == nil || !reflect.DeepEqual(not["enum"], []string{"reserved"}) || not["pattern"] != "^reserved$" {
		t.Fatalf("带 pattern 的排除 schema=%#v error=%v", pattern, err)
	}
}

// TestEncodeJSONSchema_TopLevelNullOrEmpty 核对省略参数使用对象结构
func TestEncodeJSONSchema_TopLevelNullOrEmpty(t *testing.T) {
	for _, raw := range []string{"", "   ", "null"} {
		wire, err := encodeJSONSchema(json.RawMessage(raw))
		if err != nil || !reflect.DeepEqual(wire, []any{int64(6)}) {
			t.Fatalf("schema=%q wire=%#v error=%v", raw, wire, err)
		}
	}
}

// TestEncodeJSONSchema_DirectConst 核对常量属性的类型和枚举值
func TestEncodeJSONSchema_DirectConst(t *testing.T) {
	wire, err := encodeJSONSchema(json.RawMessage(`{"type":"object","properties":{"type":{"const":"tool_call","title":"Type"}}}`))
	if err != nil || len(wire) <= 6 {
		t.Fatalf("wire=%#v error=%v", wire, err)
	}
	properties := wire[6].([]any)
	if len(properties) != 1 {
		t.Fatalf("properties=%#v", properties)
	}
	property := properties[0].([]any)
	value := property[1].([]any)
	if property[0] != "type" || len(value) <= 4 || value[0] != int64(1) || !reflect.DeepEqual(value[4], []string{"tool_call"}) {
		t.Fatalf("property=%#v", property)
	}
}

// TestEncodeFunctionDeclaration_MCPEdgeSchemas 验证真实 MCP 工具 Schema（空 type 数组、单值/多值 type 数组、Draft-07 元组 items 等）不会以 400 失败
func TestEncodeFunctionDeclaration_MCPEdgeSchemas(t *testing.T) {
	cases := []struct {
		name   string
		schema string
	}{
		{"empty_type_array_root", `{"type":"object","properties":{"payload":{"type":[]}}}`},
		{"empty_type_array_with_unknown_keyword", `{"type":"object","properties":{"payload":{"type":[],"exclusiveMaximum":10}}}`},
		{"single_type_array_with_unknown_keyword", `{"type":"object","properties":{"count":{"type":["integer","null"],"exclusiveMaximum":10}}}`},
		{"multi_type_array_with_unknown_keyword", `{"type":"object","properties":{"id":{"type":["string","integer","null"],"exclusiveMaximum":10}}}`},
		{"draft07_tuple_items", `{"type":"object","properties":{"coords":{"type":"array","items":[{"type":"number"},{"type":"number"}],"minItems":2}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decl := FunctionDeclaration{
				Name:        "mcp_tool_" + tc.name,
				Description: "MCP tool schema regression test",
				Parameters:  json.RawMessage(tc.schema),
			}
			wire, err := encodeFunctionDeclaration(decl)
			if err != nil {
				t.Fatalf("encodeFunctionDeclaration(%s) failed: %v", tc.name, err)
			}
			if len(wire) < 3 {
				t.Fatalf("unexpected wire declaration: %#v", wire)
			}
			params, ok := wire[2].([]any)
			if !ok || len(params) == 0 || schemaWireNeedsBuild(params) {
				t.Fatalf("invalid playground schema wire: %#v", wire[2])
			}
		})
	}
}

// TestQuotaAndAuthHardening 验证额度分类优先级、空凭证 BoundCookieLifetime 与拒绝字节边界
func TestQuotaAndAuthHardening(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	errPlanWithDelay := &RPCError{
		StatusCode:   429,
		Code:         8,
		Message:      "You have reached your usage limit. Please try again later.",
		PerUserQuota: true,
		RetryDelay:   90 * time.Second,
	}
	cd, ok := QuotaCooldownForError(errPlanWithDelay, now)
	if !ok {
		t.Fatal("expected quota cooldown for 429")
	}
	if cd.Kind != PlanLimitKind {
		t.Fatalf("expected kind %q even when RetryDelay > 0, got %q", PlanLimitKind, cd.Kind)
	}
	if !cd.Until.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("expected RetryDelay deadline, got %v", cd.Until)
	}

	errZeroWithReset := &RPCError{
		StatusCode: 429,
		Code:       8,
		Message:    "Quota exceeded for metric: limit: 0, resets in 5 minutes",
	}
	cdZero, ok := QuotaCooldownForError(errZeroWithReset, now)
	if !ok || cdZero.Kind != "无配额" {
		t.Fatalf("expected zero quota kind to be preserved, got %#v", cdZero)
	}

	var partial CooldownState
	partial.RejectedUntil = now.Add(5 * time.Minute)
	if partial.rejects(128, now) {
		t.Fatal("zero RejectedSize must not reject valid payloads")
	}
	partial.RejectedSize = 100
	if partial.rejects(0, now) {
		t.Fatal("unknown zero request size must not be rejected")
	}

	var st StorageState
	if got := st.BoundCookieLifetime(BoundSession{}, now); got != 0 {
		t.Fatalf("empty BoundSession credentials must return 0 lifetime, got %v", got)
	}
	st.Cookies = []StateCookie{
		{Name: "__Secure-1PSIDRTS", Domain: ".google.com", Path: "/", Value: "fresh", Expires: float64(now.Add(30 * time.Minute).Unix())},
		{Name: "__Secure-1PSIDRTS", Domain: ".google.com", Path: "/expired", Value: "old", Expires: float64(now.Add(-5 * time.Minute).Unix())},
	}
	if got := st.BoundCookieLifetime(BoundSession{Credentials: []string{"__Secure-1PSIDRTS"}}, now); got < 29*time.Minute {
		t.Fatalf("expected fresh cookie lifetime to win over stale duplicate, got %v", got)
	}
}

// TestEncodeBuildGenerateRequest_StreamingIncludesThoughtsWhenHideThinking 验证 Build 流式请求在 HideThinking=true 时
// 仍向上游开启 includeThoughts 以触发首事件保活，非流式则保持按 HideThinking 关闭。
func TestEncodeBuildGenerateRequest_StreamingIncludesThoughtsWhenHideThinking(t *testing.T) {
	defaults := GenerationDefaults{
		Thinking:             true,
		ThinkingLevel:        true,
		DefaultThinkingLevel: 3,
		ThinkingLevels:       []int64{1, 2, 3, 5},
	}
	cfg := GenerationConfig{
		ReasoningEffort: "high",
		HideThinking:    true,
	}
	streamCfg, err := encodeBuildGenerationConfig(cfg, defaults, false)
	if err != nil {
		t.Fatalf("encodeBuildGenerationConfig(stream) failed: %v", err)
	}
	tc, _ := streamCfg["thinkingConfig"].(map[string]any)
	if tc == nil || tc["includeThoughts"] != true {
		t.Fatalf("expected includeThoughts=true for streaming build request, got %#v", streamCfg["thinkingConfig"])
	}

	unaryCfg, err := encodeBuildGenerationConfig(cfg, defaults, true)
	if err != nil {
		t.Fatalf("encodeBuildGenerationConfig(unary) failed: %v", err)
	}
	utc, _ := unaryCfg["thinkingConfig"].(map[string]any)
	if utc == nil || utc["includeThoughts"] != false {
		t.Fatalf("expected includeThoughts=false for unary build request with HideThinking=true, got %#v", unaryCfg["thinkingConfig"])
	}
}
