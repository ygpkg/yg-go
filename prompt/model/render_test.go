package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ygpkg/yg-go/prompt/model"
)

func intPtr(v int) *int { return &v }

func assertValidationError(t *testing.T, err error, wantIs error, wantField, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error (is %v, field=%q code=%q), got nil", wantIs, wantField, wantCode)
	}
	if wantIs != nil && !errors.Is(err, wantIs) {
		t.Fatalf("errors.Is(%v, %v) = false; err=%v", err, wantIs, err)
	}
	var ve *model.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *ValidationError, got %T: %v", err, err)
	}
	if wantField != "" && ve.Field != wantField {
		t.Errorf("ValidationError.Field = %q, want %q; err=%v", ve.Field, wantField, err)
	}
	if wantCode != "" && ve.Code != wantCode {
		t.Errorf("ValidationError.Code = %q, want %q; err=%v", ve.Code, wantCode, err)
	}
	if ve.Message == "" {
		t.Errorf("ValidationError.Message is empty")
	}
}

func TestExtractVariableNames(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    []string
	}{
		{"simple", "Hello {{.Name}}", []string{"Name"}},
		{"dedup-sorted", "{{.B}} {{.A}} {{.B}}", []string{"A", "B"}},
		{"pipe-func", "{{.A | Upper}}", []string{"A"}},
		{"define-template", `{{define "x"}}{{.A}}{{end}}{{template "x" .}}`, []string{"A"}},
		{"comment-ignored", `{{/* {{.Ignored}} */}}hi {{.A}}`, []string{"A"}},
		{"local-var", "{{$n := .Count}}{{$n}}", []string{"Count"}},
		{"dollar-root", "{{$.A}}", []string{"A"}},
		{"if", "{{if .Flag}}{{.Name}}{{else}}{{.Fallback}}{{end}}", []string{"Fallback", "Flag", "Name"}},
		{"func-args", "{{.Name | Trunct 10}}", []string{"Name"}},
		{"no-vars", "plain text", []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := model.ExtractVariableNames(tc.content)
			if err != nil {
				t.Fatalf("ExtractVariableNames(%q) error: %v", tc.content, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ExtractVariableNames(%q) = %v, want %v", tc.content, got, tc.want)
			}
		})
	}
}

func TestExtractVariableNamesRejects(t *testing.T) {
	t.Run("dot", func(t *testing.T) {
		_, err := model.ExtractVariableNames("{{.}}")
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
	})
	t.Run("nested", func(t *testing.T) {
		_, err := model.ExtractVariableNames("{{.A.B}}")
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
	})
	t.Run("nested-in-define", func(t *testing.T) {
		_, err := model.ExtractVariableNames(`{{define "x"}}{{.A.B}}{{end}}{{template "x" .}}`)
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
	})
	t.Run("dot-output-with-define", func(t *testing.T) {
		_, err := model.ExtractVariableNames(`{{define "x"}}{{.}}{{end}}{{template "x" .}}`)
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
	})
	t.Run("unknown-func", func(t *testing.T) {
		// 白名单外的函数在解析期就会失败，说明解析挂了 DefaultFuncMap。
		_, err := model.ExtractVariableNames("{{.A | NotWhitelisted}}")
		assertValidationError(t, err, model.ErrTemplateParseFailed, "content", model.CodeInvalidContent)
	})
	t.Run("parse-error", func(t *testing.T) {
		_, err := model.ExtractVariableNames("{{.A")
		assertValidationError(t, err, model.ErrTemplateParseFailed, "content", model.CodeInvalidContent)
	})
}

func TestValidateVariableKeys(t *testing.T) {
	ctx := context.Background()

	t.Run("valid-with-functions", func(t *testing.T) {
		keys := []model.VarKey{
			{Name: "Name", Type: model.VarKeyTypeString, Required: true, MaxLength: 20},
			{Name: "Items", Type: model.VarKeyTypeList},
		}
		if err := model.ValidateVariableKeys(ctx, "{{.Name | Upper}}: {{.Items | JoinComma}}", keys); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("valid-define-template", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString}}
		content := `{{define "x"}}{{.A}}{{end}}{{template "x" .}}`
		if err := model.ValidateVariableKeys(ctx, content, keys); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("valid-unused-declaration", func(t *testing.T) {
		keys := []model.VarKey{{Name: "Unused", Type: model.VarKeyTypeString, Default: "x"}}
		if err := model.ValidateVariableKeys(ctx, "plain", keys); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("empty-content", func(t *testing.T) {
		err := model.ValidateVariableKeys(ctx, "", nil)
		assertValidationError(t, err, model.ErrEmptyContent, "content", model.CodeInvalidContent)
	})

	t.Run("content-too-large", func(t *testing.T) {
		err := model.ValidateVariableKeys(ctx, strings.Repeat("a", model.MaxContentBytes+1), nil)
		assertValidationError(t, err, model.ErrPromptTooLarge, "content", model.CodeTooLarge)
	})

	t.Run("content-at-limit", func(t *testing.T) {
		if err := model.ValidateVariableKeys(ctx, strings.Repeat("a", model.MaxContentBytes), nil); err != nil {
			t.Fatalf("content at limit should pass: %v", err)
		}
	})

	t.Run("too-many-variables", func(t *testing.T) {
		keys := make([]model.VarKey, 0, model.MaxVariables+1)
		for i := 0; i <= model.MaxVariables; i++ {
			keys = append(keys, model.VarKey{Name: "v" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + strings.Repeat("y", i/26), Type: model.VarKeyTypeString})
		}
		// 保证变量名唯一
		for i := range keys {
			keys[i].Name = "v" + strings.Repeat("a", 1) + string(rune('a'+i/26)) + string(rune('a'+i%26))
		}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrPromptTooLarge, "variable_keys", model.CodeTooLarge)
	})

	t.Run("declarations-too-large", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString, Desc: strings.Repeat("d", model.MaxVariableKeysBytes)}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrPromptTooLarge, "variable_keys", model.CodeTooLarge)
	})

	t.Run("invalid-variable-name", func(t *testing.T) {
		keys := []model.VarKey{{Name: "1bad", Type: model.VarKeyTypeString}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidVarKeyType, "1bad", model.CodeInvalidVariable)
	})

	t.Run("variable-name-too-long", func(t *testing.T) {
		name := "a" + strings.Repeat("b", 64)
		keys := []model.VarKey{{Name: name, Type: model.VarKeyTypeString}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidVarKeyType, name, model.CodeInvalidVariable)
	})

	t.Run("duplicate-variable", func(t *testing.T) {
		keys := []model.VarKey{
			{Name: "A", Type: model.VarKeyTypeString},
			{Name: "A", Type: model.VarKeyTypeString},
		}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidVarKeyType, "A", model.CodeDuplicateVariable)
	})

	t.Run("invalid-type", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.EnumType("date")}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidVarKeyType, "A", model.CodeInvalidType)
	})

	t.Run("enum-without-values", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeEnum}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidVarKeyType, "A", model.CodeInvalidEnum)
	})

	t.Run("default-type-mismatch", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeInt, Default: "abc"}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidDefault, "A", model.CodeInvalidDefault)
	})

	t.Run("default-out-of-range", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeInt, Default: 5, Max: intPtr(3)}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidDefault, "A", model.CodeInvalidDefault)
	})

	t.Run("default-not-in-enum", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeEnum, EnumValues: []string{"a", "b"}, Default: "c"}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidDefault, "A", model.CodeInvalidDefault)
	})

	t.Run("required-and-default", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString, Required: true, Default: "x"}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidDefault, "A", model.CodeRequiredAndDefault)
	})

	t.Run("min-greater-than-max", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeInt, Min: intPtr(10), Max: intPtr(1)}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidVarKeyType, "A", model.CodeInvalidRange)
	})

	t.Run("negative-max-length", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString, MaxLength: -1}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidVarKeyType, "A", model.CodeInvalidMaxLength)
	})

	t.Run("negative-max-items", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeList, MaxItems: -1}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidVarKeyType, "A", model.CodeInvalidMaxItems)
	})

	t.Run("default-rune-length", func(t *testing.T) {
		// "你好世界" 4 个 rune、12 字节：按 rune 计长应超过 max_length=3。
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString, MaxLength: 3, Default: "你好世界"}}
		err := model.ValidateVariableKeys(ctx, "plain", keys)
		assertValidationError(t, err, model.ErrInvalidDefault, "A", model.CodeInvalidDefault)

		okKeys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString, MaxLength: 3, Default: "你好世"}}
		if err := model.ValidateVariableKeys(ctx, "plain", okKeys); err != nil {
			t.Fatalf("3 runes with max_length=3 should pass: %v", err)
		}
	})

	t.Run("undeclared-variable", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString}}
		err := model.ValidateVariableKeys(ctx, "{{.B}}", keys)
		assertValidationError(t, err, model.ErrUndeclaredVariable, "content", model.CodeUndeclaredVariable)
	})

	t.Run("dot-rejected", func(t *testing.T) {
		err := model.ValidateVariableKeys(ctx, "{{.}}", nil)
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
	})

	t.Run("nested-rejected", func(t *testing.T) {
		err := model.ValidateVariableKeys(ctx, "{{.A.B}}", []model.VarKey{{Name: "A", Type: model.VarKeyTypeString}})
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
	})

	t.Run("parse-variable-keys-valid", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString}}
		got, err := model.ParseVariableKeys(ctx, "{{.A}}", keys)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(got, keys) {
			t.Fatalf("ParseVariableKeys = %#v, want %#v", got, keys)
		}
	})

	t.Run("parse-variable-keys-error", func(t *testing.T) {
		_, err := model.ParseVariableKeys(ctx, "{{.}}", nil)
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
	})
}

func TestValidatePromptValue(t *testing.T) {
	ctx := context.Background()

	t.Run("required-missing", func(t *testing.T) {
		keys := []model.VarKey{{Name: "Name", Type: model.VarKeyTypeString, Required: true}}
		_, err := model.ValidatePromptValue(ctx, keys, map[string]any{})
		assertValidationError(t, err, model.ErrMissingRequiredVar, "Name", model.CodeMissingRequired)
	})

	t.Run("required-nil", func(t *testing.T) {
		keys := []model.VarKey{{Name: "Name", Type: model.VarKeyTypeString, Required: true}}
		_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"Name": nil})
		assertValidationError(t, err, model.ErrMissingRequiredVar, "Name", model.CodeMissingRequired)
	})

	t.Run("optional-zero-values", func(t *testing.T) {
		keys := []model.VarKey{
			{Name: "S", Type: model.VarKeyTypeString},
			{Name: "I", Type: model.VarKeyTypeInt},
			{Name: "F", Type: model.VarKeyTypeFloat},
			{Name: "B", Type: model.VarKeyTypeBool},
			{Name: "L", Type: model.VarKeyTypeList},
			{Name: "E", Type: model.VarKeyTypeEnum, EnumValues: []string{"a"}},
		}
		got, err := model.ValidatePromptValue(ctx, keys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := map[string]any{
			"S": "", "I": 0, "F": float64(0), "B": false, "L": []any{}, "E": "",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("zero values = %#v, want %#v", got, want)
		}
	})

	t.Run("optional-default", func(t *testing.T) {
		keys := []model.VarKey{
			{Name: "S", Type: model.VarKeyTypeString, Default: "d"},
			{Name: "I", Type: model.VarKeyTypeInt, Default: float64(3)},
			{Name: "L", Type: model.VarKeyTypeList, Default: []string{"a", "b"}},
		}
		got, err := model.ValidatePromptValue(ctx, keys, map[string]any{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["S"] != "d" || got["I"] != 3 {
			t.Fatalf("unexpected defaults: %#v", got)
		}
		if !reflect.DeepEqual(got["L"], []any{"a", "b"}) {
			t.Fatalf("list default = %#v, want []any{a,b}", got["L"])
		}
	})

	t.Run("provided-overrides-default", func(t *testing.T) {
		keys := []model.VarKey{{Name: "S", Type: model.VarKeyTypeString, Default: "d"}}
		got, err := model.ValidatePromptValue(ctx, keys, map[string]any{"S": "v"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["S"] != "v" {
			t.Fatalf("S = %v, want v", got["S"])
		}
	})

	t.Run("int-strict", func(t *testing.T) {
		keys := []model.VarKey{{Name: "N", Type: model.VarKeyTypeInt}}
		valid := []any{3, int64(4), float64(3.0), json.Number("5")}
		for _, v := range valid {
			got, err := model.ValidatePromptValue(ctx, keys, map[string]any{"N": v})
			if err != nil {
				t.Fatalf("int value %T(%v) should pass: %v", v, v, err)
			}
			if _, ok := got["N"].(int); !ok {
				t.Fatalf("normalized int value has type %T, want int", got["N"])
			}
		}
		for _, v := range []any{3.9, float64(3.0001), "3", true, []any{1}} {
			_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"N": v})
			assertValidationError(t, err, model.ErrInvalidValueType, "N", model.CodeInvalidValueType)
		}
	})

	t.Run("int-range", func(t *testing.T) {
		keys := []model.VarKey{{Name: "N", Type: model.VarKeyTypeInt, Min: intPtr(1), Max: intPtr(5)}}
		for _, v := range []any{1, 5} {
			if _, err := model.ValidatePromptValue(ctx, keys, map[string]any{"N": v}); err != nil {
				t.Fatalf("in-range value %v should pass: %v", v, err)
			}
		}
		for _, v := range []any{0, 6} {
			_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"N": v})
			assertValidationError(t, err, model.ErrIntRangeExceeded, "N", model.CodeOutOfRange)
		}
	})

	t.Run("float-range", func(t *testing.T) {
		keys := []model.VarKey{{Name: "F", Type: model.VarKeyTypeFloat, Min: intPtr(1), Max: intPtr(5)}}
		for _, v := range []any{1.5, 5.0, 3} {
			if _, err := model.ValidatePromptValue(ctx, keys, map[string]any{"F": v}); err != nil {
				t.Fatalf("in-range float %v should pass: %v", v, err)
			}
		}
		for _, v := range []any{0.5, 5.5} {
			_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"F": v})
			assertValidationError(t, err, model.ErrFloatRangeExceeded, "F", model.CodeOutOfRange)
		}
		_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"F": "1.5"})
		assertValidationError(t, err, model.ErrInvalidValueType, "F", model.CodeInvalidValueType)
	})

	t.Run("string-rune-length", func(t *testing.T) {
		keys := []model.VarKey{{Name: "S", Type: model.VarKeyTypeString, MaxLength: 3}}
		if _, err := model.ValidatePromptValue(ctx, keys, map[string]any{"S": "你好世"}); err != nil {
			t.Fatalf("3 runes with max_length=3 should pass: %v", err)
		}
		_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"S": "你好世界"})
		assertValidationError(t, err, model.ErrStringLengthExceeded, "S", model.CodeMaxLength)
	})

	t.Run("string-type", func(t *testing.T) {
		keys := []model.VarKey{{Name: "S", Type: model.VarKeyTypeString}}
		_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"S": 1})
		assertValidationError(t, err, model.ErrInvalidValueType, "S", model.CodeInvalidValueType)
	})

	t.Run("enum", func(t *testing.T) {
		keys := []model.VarKey{{Name: "E", Type: model.VarKeyTypeEnum, EnumValues: []string{"a", "b"}}}
		got, err := model.ValidatePromptValue(ctx, keys, map[string]any{"E": "b"})
		if err != nil || got["E"] != "b" {
			t.Fatalf("valid enum failed: got=%v err=%v", got, err)
		}
		_, err = model.ValidatePromptValue(ctx, keys, map[string]any{"E": "c"})
		assertValidationError(t, err, model.ErrEnumValueMismatch, "E", model.CodeEnumMismatch)
		_, err = model.ValidatePromptValue(ctx, keys, map[string]any{"E": 1})
		assertValidationError(t, err, model.ErrInvalidValueType, "E", model.CodeInvalidValueType)
	})

	t.Run("bool", func(t *testing.T) {
		keys := []model.VarKey{{Name: "B", Type: model.VarKeyTypeBool}}
		if _, err := model.ValidatePromptValue(ctx, keys, map[string]any{"B": true}); err != nil {
			t.Fatalf("bool true failed: %v", err)
		}
		_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"B": "true"})
		assertValidationError(t, err, model.ErrInvalidValueType, "B", model.CodeInvalidValueType)
	})

	t.Run("list", func(t *testing.T) {
		keys := []model.VarKey{{Name: "L", Type: model.VarKeyTypeList, MaxItems: 2}}
		for _, v := range []any{[]any{"a", "b"}, []string{"a"}} {
			if _, err := model.ValidatePromptValue(ctx, keys, map[string]any{"L": v}); err != nil {
				t.Fatalf("list %T should pass: %v", v, err)
			}
		}
		_, err := model.ValidatePromptValue(ctx, keys, map[string]any{"L": []any{"a", "b", "c"}})
		assertValidationError(t, err, model.ErrListTooManyItems, "L", model.CodeMaxItems)
		_, err = model.ValidatePromptValue(ctx, keys, map[string]any{"L": []int{1, 2}})
		assertValidationError(t, err, model.ErrInvalidValueType, "L", model.CodeInvalidValueType)
		_, err = model.ValidatePromptValue(ctx, keys, map[string]any{"L": "a,b"})
		assertValidationError(t, err, model.ErrInvalidValueType, "L", model.CodeInvalidValueType)
	})

	t.Run("extra-values-ignored", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.VarKeyTypeString}}
		got, err := model.ValidatePromptValue(ctx, keys, map[string]any{"A": "x", "Extra": "y"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, ok := got["Extra"]; ok {
			t.Fatalf("extra value should not be in normalized result")
		}
	})

	t.Run("invalid-declaration-caught", func(t *testing.T) {
		keys := []model.VarKey{{Name: "A", Type: model.EnumType("bad")}}
		_, err := model.ValidatePromptValue(ctx, keys, map[string]any{})
		assertValidationError(t, err, model.ErrInvalidVarKeyType, "A", model.CodeInvalidType)
	})
}

func TestValidateAndRender(t *testing.T) {
	ctx := context.Background()

	t.Run("basic", func(t *testing.T) {
		keys := []model.VarKey{{Name: "Name", Type: model.VarKeyTypeString, Required: true}}
		got, err := model.ValidateAndRender(ctx, "Hello {{.Name}}", keys, map[string]any{"Name": "Ada"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "Hello Ada" {
			t.Fatalf("rendered = %q, want %q", got, "Hello Ada")
		}
	})

	t.Run("default-and-zero", func(t *testing.T) {
		keys := []model.VarKey{
			{Name: "S", Type: model.VarKeyTypeString, Default: "world"},
			{Name: "I", Type: model.VarKeyTypeInt},
			{Name: "F", Type: model.VarKeyTypeFloat},
			{Name: "B", Type: model.VarKeyTypeBool},
			{Name: "L", Type: model.VarKeyTypeList},
		}
		got, err := model.ValidateAndRender(ctx, "{{.S}}|{{.I}}|{{.F}}|{{.B}}|{{.L}}", keys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "world|0|0|false|[]" {
			t.Fatalf("rendered = %q, want %q", got, "world|0|0|false|[]")
		}
		if strings.Contains(got, "<no value>") {
			t.Fatalf("rendered contains <no value>: %q", got)
		}
	})

	t.Run("optional-string-zero", func(t *testing.T) {
		keys := []model.VarKey{{Name: "S", Type: model.VarKeyTypeString}}
		got, err := model.ValidateAndRender(ctx, "x{{.S}}y", keys, map[string]any{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "xy" {
			t.Fatalf("rendered = %q, want %q", got, "xy")
		}
	})

	t.Run("required-missing", func(t *testing.T) {
		keys := []model.VarKey{{Name: "Name", Type: model.VarKeyTypeString, Required: true}}
		_, err := model.ValidateAndRender(ctx, "Hello {{.Name}}", keys, nil)
		assertValidationError(t, err, model.ErrMissingRequiredVar, "Name", model.CodeMissingRequired)
	})

	t.Run("define-template", func(t *testing.T) {
		keys := []model.VarKey{{Name: "Name", Type: model.VarKeyTypeString, Required: true}}
		content := `{{define "x"}}Hi {{.Name}}{{end}}{{template "x" .}}`
		got, err := model.ValidateAndRender(ctx, content, keys, map[string]any{"Name": "Ada"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "Hi Ada" {
			t.Fatalf("rendered = %q, want %q", got, "Hi Ada")
		}
	})

	t.Run("functions", func(t *testing.T) {
		keys := []model.VarKey{
			{Name: "Name", Type: model.VarKeyTypeString, Required: true},
			{Name: "Items", Type: model.VarKeyTypeList, Required: true},
		}
		got, err := model.ValidateAndRender(ctx, "{{.Name | Upper}} / {{Trunct .Name 5}} / {{.Items | JoinComma}}", keys,
			map[string]any{"Name": "abcdef", "Items": []any{"x", "y"}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "ABCDEF / ab... / x, y" {
			t.Fatalf("rendered = %q", got)
		}
		// []string 也可用于 JoinComma。
		got, err = model.ValidateAndRender(ctx, "{{.Items | JoinComma}}", keys,
			map[string]any{"Name": "a", "Items": []string{"p", "q"}})
		if err != nil || got != "p, q" {
			t.Fatalf("rendered = %q, err=%v", got, err)
		}
	})

	t.Run("if-block", func(t *testing.T) {
		keys := []model.VarKey{{Name: "Flag", Type: model.VarKeyTypeBool}}
		got, err := model.ValidateAndRender(ctx, "{{if .Flag}}yes{{else}}no{{end}}", keys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "no" {
			t.Fatalf("rendered = %q, want no", got)
		}
		got, err = model.ValidateAndRender(ctx, "{{if .Flag}}yes{{else}}no{{end}}", keys, map[string]any{"Flag": true})
		if err != nil || got != "yes" {
			t.Fatalf("rendered = %q, err=%v", got, err)
		}
	})

	t.Run("int-no-truncation", func(t *testing.T) {
		keys := []model.VarKey{{Name: "N", Type: model.VarKeyTypeInt, Required: true}}
		_, err := model.ValidateAndRender(ctx, "{{.N}}", keys, map[string]any{"N": 3.9})
		assertValidationError(t, err, model.ErrInvalidValueType, "N", model.CodeInvalidValueType)
		got, err := model.ValidateAndRender(ctx, "{{.N}}", keys, map[string]any{"N": 3.0})
		if err != nil || got != "3" {
			t.Fatalf("rendered = %q, err=%v", got, err)
		}
	})

	t.Run("string-rune-limit", func(t *testing.T) {
		keys := []model.VarKey{{Name: "S", Type: model.VarKeyTypeString, MaxLength: 2}}
		_, err := model.ValidateAndRender(ctx, "{{.S}}", keys, map[string]any{"S": "你好世"})
		assertValidationError(t, err, model.ErrStringLengthExceeded, "S", model.CodeMaxLength)
	})

	t.Run("list-render", func(t *testing.T) {
		keys := []model.VarKey{{Name: "L", Type: model.VarKeyTypeList, Required: true}}
		got, err := model.ValidateAndRender(ctx, "{{.L}}", keys, map[string]any{"L": []string{"a", "b"}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "[a b]" {
			t.Fatalf("rendered = %q, want [a b]", got)
		}
	})

	t.Run("dot-and-nested-rejected", func(t *testing.T) {
		_, err := model.ValidateAndRender(ctx, "{{.}}", nil, nil)
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
		_, err = model.ValidateAndRender(ctx, "{{.A.B}}", []model.VarKey{{Name: "A", Type: model.VarKeyTypeString}}, nil)
		assertValidationError(t, err, model.ErrUnsupportedTemplate, "content", model.CodeUnsupportedTemplate)
	})

	t.Run("render-exec-error", func(t *testing.T) {
		keys := []model.VarKey{{Name: "Name", Type: model.VarKeyTypeInt, Required: true}}
		_, err := model.ValidateAndRender(ctx, "{{.Name | Upper}}", keys, map[string]any{"Name": 5})
		assertValidationError(t, err, model.ErrTemplateRenderFailed, "content", model.CodeInvalidContent)
	})
}

func TestValidationErrorShape(t *testing.T) {
	err := model.NewValidationError("content", model.CodeInvalidContent, "bad", model.ErrEmptyContent)
	var ve *model.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("errors.As failed")
	}
	if ve.Field != "content" || ve.Code != model.CodeInvalidContent || ve.Message != "bad" {
		t.Fatalf("unexpected validation error: %#v", ve)
	}
	if !errors.Is(err, model.ErrEmptyContent) {
		t.Fatalf("Unwrap lost sentinel")
	}
	raw, marshalErr := json.Marshal(ve)
	if marshalErr != nil {
		t.Fatalf("marshal failed: %v", marshalErr)
	}
	if !strings.Contains(string(raw), `"field":"content"`) || !strings.Contains(string(raw), `"code":"invalid_content"`) {
		t.Fatalf("unexpected json: %s", raw)
	}
}
