package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"
	"unicode/utf8"
)

// 校验上限（与设计契约一致）。
const (
	// MaxContentBytes 是模板正文的字节上限（64 KiB）。
	MaxContentBytes = 64 * 1024
	// MaxVariableKeysBytes 是变量声明 JSON 的字节上限（32 KiB）。
	MaxVariableKeysBytes = 32 * 1024
	// MaxVariables 是单条 prompt 允许声明的变量数量上限。
	MaxVariables = 50
	// MaxPreviewValuesBytes 是预览值的字节上限（64 KiB）。
	MaxPreviewValuesBytes = 64 * 1024
	// MaxNameRunes 是 name 的最大字符数（rune）。
	MaxNameRunes = 128
	// MaxDescribeRunes 是 describe 的最大字符数（rune）。
	MaxDescribeRunes = 255
)

var varNamePattern = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]{0,63}$")

// DefaultFuncMap 是模板白名单函数集合。
var DefaultFuncMap = template.FuncMap{
	"Upper":     strings.ToUpper,
	"Lower":     strings.ToLower,
	"Trunct":    truncFunc,
	"JoinComma": joinCommaFunc,
}

// truncFunc 按 rune 截断字符串，超出部分以省略号替代。
func truncFunc(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return string(rs[:maxLen])
	}
	return string(rs[:maxLen-3]) + "..."
}

// joinCommaFunc 以逗号连接列表元素，兼容 []string 与 []any（模板中的 list 变量）。
func joinCommaFunc(value any) string {
	rv := reflect.ValueOf(value)
	if !rv.IsValid() || (rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array) {
		return fmt.Sprint(value)
	}
	parts := make([]string, 0, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		parts = append(parts, fmt.Sprint(rv.Index(i).Interface()))
	}
	return strings.Join(parts, ", ")
}

// ExtractVariableNames 从 Go template AST 中提取根变量名（{{.VarName}}），去重后按字典序返回。
//
// 解析时挂 DefaultFuncMap；遍历 t.Templates() 覆盖 define/template。
// 拒绝 {{.}}（未绑定变量，{{template "x" .}} 传参除外）与 {{.A.B}} 等嵌套字段。
func ExtractVariableNames(content string) ([]string, error) {
	return extractVariableNames(content)
}

func extractVariableNames(content string) ([]string, error) {
	t, err := template.New("prompt_extract").Funcs(DefaultFuncMap).Parse(content)
	if err != nil {
		return nil, NewValidationError("content", CodeInvalidContent,
			fmt.Sprintf("模板解析失败: %v", err),
			fmt.Errorf("%w: %v", ErrTemplateParseFailed, err))
	}

	seen := make(map[string]struct{})
	for _, tmpl := range t.Templates() {
		if tmpl.Tree == nil || tmpl.Tree.Root == nil {
			continue
		}
		if err := walkAST(tmpl.Tree.Root, seen, false); err != nil {
			return nil, err
		}
	}

	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// walkAST 遍历模板 AST。allowDot 仅在 {{template "x" .}} 的参数管道中为 true，
// 用于区分「传递当前上下文」与非法输出未绑定变量 {{.}}。
func walkAST(node parse.Node, seen map[string]struct{}, allowDot bool) error {
	switch n := node.(type) {
	case nil:
		return nil
	case *parse.ListNode:
		if n == nil {
			return nil
		}
		for _, kid := range n.Nodes {
			if err := walkAST(kid, seen, allowDot); err != nil {
				return err
			}
		}
	case *parse.ActionNode:
		if n == nil {
			return nil
		}
		return walkAST(n.Pipe, seen, allowDot)
	case *parse.PipeNode:
		if n == nil {
			return nil
		}
		// n.Decl 是 {{$x := ...}} 的局部变量声明，不作为根变量提取。
		for _, cmd := range n.Cmds {
			if err := walkAST(cmd, seen, allowDot); err != nil {
				return err
			}
		}
	case *parse.CommandNode:
		if n == nil {
			return nil
		}
		for _, arg := range n.Args {
			if err := walkAST(arg, seen, allowDot); err != nil {
				return err
			}
		}
	case *parse.FieldNode:
		if n == nil || len(n.Ident) == 0 {
			return nil
		}
		if len(n.Ident) > 1 {
			return nestedFieldError(n.Ident)
		}
		seen[n.Ident[0]] = struct{}{}
	case *parse.VariableNode:
		if n == nil || len(n.Ident) == 0 {
			return nil
		}
		if n.Ident[0] == "$" {
			switch len(n.Ident) {
			case 1:
				return nil
			case 2:
				seen[n.Ident[1]] = struct{}{}
				return nil
			default:
				return nestedFieldError(n.Ident[1:])
			}
		}
		// $x 是局部变量（range / with / := 声明），不是根变量；$x.A 属于嵌套字段，拒绝。
		if len(n.Ident) > 1 {
			return nestedFieldError(n.Ident)
		}
	case *parse.DotNode:
		if allowDot {
			return nil
		}
		return NewValidationError("content", CodeUnsupportedTemplate,
			"不支持未绑定变量 {{.}}",
			fmt.Errorf("%w: dot node {{.}}", ErrUnsupportedTemplate))
	case *parse.ChainNode:
		return NewValidationError("content", CodeUnsupportedTemplate,
			"不支持链式嵌套字段",
			fmt.Errorf("%w: chain node", ErrUnsupportedTemplate))
	case *parse.IfNode:
		if n == nil {
			return nil
		}
		if err := walkAST(n.Pipe, seen, false); err != nil {
			return err
		}
		if err := walkAST(n.List, seen, false); err != nil {
			return err
		}
		if n.ElseList != nil {
			return walkAST(n.ElseList, seen, false)
		}
	case *parse.RangeNode:
		if n == nil {
			return nil
		}
		if err := walkAST(n.Pipe, seen, false); err != nil {
			return err
		}
		if err := walkAST(n.List, seen, false); err != nil {
			return err
		}
		if n.ElseList != nil {
			return walkAST(n.ElseList, seen, false)
		}
	case *parse.WithNode:
		if n == nil {
			return nil
		}
		if err := walkAST(n.Pipe, seen, false); err != nil {
			return err
		}
		if err := walkAST(n.List, seen, false); err != nil {
			return err
		}
		if n.ElseList != nil {
			return walkAST(n.ElseList, seen, false)
		}
	case *parse.TemplateNode:
		// {{template "x" .}} 的 . 是上下文传递，允许；其中 {{.A}} 仍正常提取。
		if n != nil && n.Pipe != nil {
			return walkAST(n.Pipe, seen, true)
		}
	case *parse.BoolNode, *parse.BreakNode, *parse.CommentNode, *parse.ContinueNode,
		*parse.IdentifierNode, *parse.NilNode, *parse.NumberNode, *parse.StringNode, *parse.TextNode:
		return nil
	}
	return nil
}

func nestedFieldError(idents []string) error {
	name := strings.Join(idents, ".")
	return NewValidationError("content", CodeUnsupportedTemplate,
		fmt.Sprintf("不支持嵌套字段 {{.%s}}", name),
		fmt.Errorf("%w: nested field %s", ErrUnsupportedTemplate, name))
}

// ParseVariableKeys 解析模板并校验变量声明，返回原声明切片（允许声明多于实际引用）。
func ParseVariableKeys(ctx context.Context, content string, declaredKeys []VarKey) ([]VarKey, error) {
	if err := ValidateVariableKeys(ctx, content, declaredKeys); err != nil {
		return nil, err
	}
	return declaredKeys, nil
}

// ValidateVariableKeys 执行声明级校验（不需要变量值）：
// 正文大小/可解析、全部 define 模板遍历、拒绝 {{.}} 与嵌套字段、未声明变量、
// 变量名/数量/类型/enum/default/required+default/min≤max/max_length/max_items。
func ValidateVariableKeys(ctx context.Context, content string, keys []VarKey) error {
	if content == "" {
		return NewValidationError("content", CodeInvalidContent, "模板内容不能为空", ErrEmptyContent)
	}
	if len(content) > MaxContentBytes {
		return NewValidationError("content", CodeTooLarge,
			fmt.Sprintf("模板正文超过 %d 字节上限", MaxContentBytes), ErrPromptTooLarge)
	}
	if err := validateVariableDeclarations(keys); err != nil {
		return err
	}

	names, err := extractVariableNames(content)
	if err != nil {
		return err
	}
	declared := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		declared[key.Name] = struct{}{}
	}
	for _, name := range names {
		if _, ok := declared[name]; !ok {
			return NewValidationError("content", CodeUndeclaredVariable,
				fmt.Sprintf("变量 %s 未在 variable_keys 中声明", name),
				fmt.Errorf("%w: %s", ErrUndeclaredVariable, name))
		}
	}
	return nil
}

// validateVariableDeclarations 校验变量声明本身，不解析正文。
func validateVariableDeclarations(keys []VarKey) error {
	if len(keys) > MaxVariables {
		return NewValidationError("variable_keys", CodeTooLarge,
			fmt.Sprintf("变量数量超过上限 %d", MaxVariables), ErrPromptTooLarge)
	}
	if len(keys) > 0 {
		raw, err := json.Marshal(keys)
		if err != nil {
			return NewValidationError("variable_keys", CodeInvalidVariable,
				fmt.Sprintf("变量声明无法序列化: %v", err), ErrInvalidVarKeyType)
		}
		if len(raw) > MaxVariableKeysBytes {
			return NewValidationError("variable_keys", CodeTooLarge,
				fmt.Sprintf("变量声明超过 %d 字节上限", MaxVariableKeysBytes), ErrPromptTooLarge)
		}
	}

	seen := make(map[string]struct{}, len(keys))
	for i := range keys {
		key := &keys[i]
		if !varNamePattern.MatchString(key.Name) {
			return NewValidationError(key.Name, CodeInvalidVariable,
				fmt.Sprintf("变量名不合法: %q", key.Name), ErrInvalidVarKeyType)
		}
		if _, dup := seen[key.Name]; dup {
			return NewValidationError(key.Name, CodeDuplicateVariable,
				fmt.Sprintf("变量重复声明: %s", key.Name), ErrInvalidVarKeyType)
		}
		seen[key.Name] = struct{}{}

		if !isValidEnumType(key.Type) {
			return NewValidationError(key.Name, CodeInvalidType,
				fmt.Sprintf("不支持的变量类型: %s", key.Type), ErrInvalidVarKeyType)
		}
		if key.Min != nil && key.Max != nil && *key.Min > *key.Max {
			return NewValidationError(key.Name, CodeInvalidRange,
				fmt.Sprintf("变量 %s 的 min(%d) 不能大于 max(%d)", key.Name, *key.Min, *key.Max),
				ErrInvalidVarKeyType)
		}
		if key.MaxLength < 0 {
			return NewValidationError(key.Name, CodeInvalidMaxLength,
				fmt.Sprintf("变量 %s 的 max_length 不能为负数", key.Name), ErrInvalidVarKeyType)
		}
		if key.MaxItems < 0 {
			return NewValidationError(key.Name, CodeInvalidMaxItems,
				fmt.Sprintf("变量 %s 的 max_items 不能为负数", key.Name), ErrInvalidVarKeyType)
		}
		if key.Type == VarKeyTypeEnum && len(key.EnumValues) == 0 {
			return NewValidationError(key.Name, CodeInvalidEnum,
				fmt.Sprintf("变量 %s 为 enum 类型，必须提供非空的 enum_values", key.Name), ErrInvalidVarKeyType)
		}
		if key.Required && key.Default != nil {
			return NewValidationError(key.Name, CodeRequiredAndDefault,
				fmt.Sprintf("变量 %s 不能同时声明 required 与 default", key.Name), ErrInvalidDefault)
		}
		if key.Default != nil {
			if _, err := normalizeValue(*key, key.Default); err != nil {
				return wrapDefaultError(key.Name, err)
			}
		}
	}
	return nil
}

func wrapDefaultError(name string, err error) error {
	detail := err.Error()
	if ve, ok := err.(*ValidationError); ok {
		detail = ve.Message
	}
	return NewValidationError(name, CodeInvalidDefault,
		fmt.Sprintf("变量 %s 的默认值不合法: %s", name, detail),
		fmt.Errorf("%w: %s", ErrInvalidDefault, detail))
}

// ValidatePromptValue 校验取值并补齐缺失的可选变量。
// 必填缺失报错；可选缺失先取 default，没有 default 按类型补零值；int 严格拒绝小数；
// list 接受 []any 与 []string。
func ValidatePromptValue(ctx context.Context, keys []VarKey, values map[string]any) (map[string]any, error) {
	if err := validateVariableDeclarations(keys); err != nil {
		return nil, err
	}
	result := make(map[string]any, len(keys))
	for _, key := range keys {
		val, exists := values[key.Name]
		if !exists || val == nil {
			if key.Required {
				return nil, NewValidationError(key.Name, CodeMissingRequired,
					fmt.Sprintf("缺少必填变量 %s", key.Name), ErrMissingRequiredVar)
			}
			if key.Default != nil {
				normalized, err := normalizeValue(key, key.Default)
				if err != nil {
					return nil, wrapDefaultError(key.Name, err)
				}
				result[key.Name] = normalized
				continue
			}
			result[key.Name] = zeroValue(key.Type)
			continue
		}
		normalized, err := normalizeValue(key, val)
		if err != nil {
			return nil, err
		}
		result[key.Name] = normalized
	}
	return result, nil
}

func zeroValue(t EnumType) any {
	switch t {
	case VarKeyTypeString, VarKeyTypeEnum:
		return ""
	case VarKeyTypeInt:
		return 0
	case VarKeyTypeFloat:
		return float64(0)
	case VarKeyTypeBool:
		return false
	case VarKeyTypeList:
		return []any{}
	default:
		return nil
	}
}

func normalizeValue(key VarKey, val any) (any, error) {
	switch key.Type {
	case VarKeyTypeString:
		s, ok := val.(string)
		if !ok {
			return nil, invalidTypeError(key, "string", val)
		}
		if key.MaxLength > 0 && utf8.RuneCountInString(s) > key.MaxLength {
			return nil, NewValidationError(key.Name, CodeMaxLength,
				fmt.Sprintf("变量 %s 长度超过上限 %d", key.Name, key.MaxLength),
				fmt.Errorf("%w: %s len=%d, max_length=%d", ErrStringLengthExceeded, key.Name, utf8.RuneCountInString(s), key.MaxLength))
		}
		return s, nil

	case VarKeyTypeEnum:
		s, ok := val.(string)
		if !ok {
			return nil, invalidTypeError(key, "enum", val)
		}
		found := false
		for _, ev := range key.EnumValues {
			if s == ev {
				found = true
				break
			}
		}
		if !found {
			return nil, NewValidationError(key.Name, CodeEnumMismatch,
				fmt.Sprintf("变量 %s 的值 %q 不在枚举范围内", key.Name, s),
				fmt.Errorf("%w: %s val=%s, enum_values=%v", ErrEnumValueMismatch, key.Name, s, key.EnumValues))
		}
		if key.MaxLength > 0 && utf8.RuneCountInString(s) > key.MaxLength {
			return nil, NewValidationError(key.Name, CodeMaxLength,
				fmt.Sprintf("变量 %s 长度超过上限 %d", key.Name, key.MaxLength),
				fmt.Errorf("%w: %s len=%d, max_length=%d", ErrStringLengthExceeded, key.Name, utf8.RuneCountInString(s), key.MaxLength))
		}
		return s, nil

	case VarKeyTypeInt:
		n, ok := toInt(val)
		if !ok {
			return nil, invalidTypeError(key, "int（仅接受整数值，不接受小数截断）", val)
		}
		if key.Min != nil && n < *key.Min {
			return nil, NewValidationError(key.Name, CodeOutOfRange,
				fmt.Sprintf("变量 %s 的值 %d 小于下限 %d", key.Name, n, *key.Min),
				fmt.Errorf("%w: %s val=%d, min=%d", ErrIntRangeExceeded, key.Name, n, *key.Min))
		}
		if key.Max != nil && n > *key.Max {
			return nil, NewValidationError(key.Name, CodeOutOfRange,
				fmt.Sprintf("变量 %s 的值 %d 大于上限 %d", key.Name, n, *key.Max),
				fmt.Errorf("%w: %s val=%d, max=%d", ErrIntRangeExceeded, key.Name, n, *key.Max))
		}
		return n, nil

	case VarKeyTypeFloat:
		f, ok := toFloat(val)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, invalidTypeError(key, "float", val)
		}
		if key.Min != nil && f < float64(*key.Min) {
			return nil, NewValidationError(key.Name, CodeOutOfRange,
				fmt.Sprintf("变量 %s 的值 %v 小于下限 %d", key.Name, f, *key.Min),
				fmt.Errorf("%w: %s val=%v, min=%d", ErrFloatRangeExceeded, key.Name, f, *key.Min))
		}
		if key.Max != nil && f > float64(*key.Max) {
			return nil, NewValidationError(key.Name, CodeOutOfRange,
				fmt.Sprintf("变量 %s 的值 %v 大于上限 %d", key.Name, f, *key.Max),
				fmt.Errorf("%w: %s val=%v, max=%d", ErrFloatRangeExceeded, key.Name, f, *key.Max))
		}
		return f, nil

	case VarKeyTypeBool:
		b, ok := val.(bool)
		if !ok {
			return nil, invalidTypeError(key, "bool", val)
		}
		return b, nil

	case VarKeyTypeList:
		items, ok := toAnySlice(val)
		if !ok {
			return nil, invalidTypeError(key, "list（[]any 或 []string）", val)
		}
		if key.MaxItems > 0 && len(items) > key.MaxItems {
			return nil, NewValidationError(key.Name, CodeMaxItems,
				fmt.Sprintf("变量 %s 的元素数量 %d 超过上限 %d", key.Name, len(items), key.MaxItems),
				fmt.Errorf("%w: %s len=%d, max_items=%d", ErrListTooManyItems, key.Name, len(items), key.MaxItems))
		}
		return items, nil

	default:
		return nil, NewValidationError(key.Name, CodeInvalidType,
			fmt.Sprintf("不支持的变量类型: %s", key.Type), ErrInvalidVarKeyType)
	}
}

func invalidTypeError(key VarKey, expected string, val any) error {
	return NewValidationError(key.Name, CodeInvalidValueType,
		fmt.Sprintf("变量 %s 期望类型 %s，实际为 %T", key.Name, expected, val),
		fmt.Errorf("%w: %s expected %s, got %T", ErrInvalidValueType, key.Name, expected, val))
}

func toInt(val any) (int, bool) {
	switch v := val.(type) {
	case int:
		return v, true
	case int8:
		return int(v), true
	case int16:
		return int(v), true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case uint:
		if uint64(v) > uint64(math.MaxInt) {
			return 0, false
		}
		return int(v), true
	case uint8:
		return int(v), true
	case uint16:
		return int(v), true
	case uint32:
		return int(v), true
	case uint64:
		if v > uint64(math.MaxInt) {
			return 0, false
		}
		return int(v), true
	case float32:
		return floatToInt(float64(v))
	case float64:
		return floatToInt(v)
	case json.Number:
		if i, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return int(i), true
		}
		if f, err := v.Float64(); err == nil {
			return floatToInt(f)
		}
		return 0, false
	default:
		return 0, false
	}
}

func floatToInt(f float64) (int, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	if f < float64(math.MinInt) || f > float64(math.MaxInt) {
		return 0, false
	}
	return int(f), true
}

func toFloat(val any) (float64, bool) {
	switch v := val.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func toAnySlice(val any) ([]any, bool) {
	switch v := val.(type) {
	case []any:
		if v == nil {
			return []any{}, true
		}
		return v, true
	case []string:
		items := make([]any, len(v))
		for i := range v {
			items[i] = v[i]
		}
		return items, true
	default:
		return nil, false
	}
}

// ValidateAndRender 先做声明级校验，再校验取值并渲染模板。
func ValidateAndRender(ctx context.Context, content string, variableKeys []VarKey, promptValue map[string]any) (string, error) {
	if err := ValidateVariableKeys(ctx, content, variableKeys); err != nil {
		return "", err
	}
	validatedValues, err := ValidatePromptValue(ctx, variableKeys, promptValue)
	if err != nil {
		return "", err
	}

	t, err := template.New("prompt_render").Funcs(DefaultFuncMap).Option("missingkey=error").Parse(content)
	if err != nil {
		return "", NewValidationError("content", CodeInvalidContent,
			fmt.Sprintf("模板解析失败: %v", err),
			fmt.Errorf("%w: %v", ErrTemplateParseFailed, err))
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, validatedValues); err != nil {
		return "", NewValidationError("content", CodeInvalidContent,
			fmt.Sprintf("模板渲染失败: %v", err),
			fmt.Errorf("%w: %v", ErrTemplateRenderFailed, err))
	}
	return buf.String(), nil
}

func isValidEnumType(t EnumType) bool {
	switch t {
	case VarKeyTypeString, VarKeyTypeInt, VarKeyTypeEnum,
		VarKeyTypeBool, VarKeyTypeFloat, VarKeyTypeList:
		return true
	default:
		return false
	}
}
