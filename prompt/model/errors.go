package model

import (
	"errors"
	"fmt"
)

// 业务哨兵错误。Store 返回的错误均可用 errors.Is 命中其中对应项。
var (
	// ErrPromptConflict 表示 CAS 冲突，或 app+group+key 唯一键冲突（由调用方按动作区分 40901 / 40902）。
	ErrPromptConflict = errors.New("prompt conflict")
	// ErrUnsupportedTemplate 表示模板使用了 {{.}}、嵌套字段等不支持的语法。
	ErrUnsupportedTemplate = errors.New("unsupported template")
	// ErrInvalidDefault 表示变量默认值不合法，或 required 与 default 同时声明。
	ErrInvalidDefault = errors.New("invalid default value")
	// ErrPromptTooLarge 表示正文超过 64 KiB、变量声明超过 32 KiB 或变量数量超过 50。
	ErrPromptTooLarge = errors.New("prompt too large")
	// ErrPromptTableMissing 表示 core_prompts / core_prompt_versions 表不存在。
	ErrPromptTableMissing = errors.New("prompt table missing")
	// ErrPromptNotFound 表示 prompt 不存在或已软删。
	ErrPromptNotFound = errors.New("prompt not found")
	// ErrPromptDisabled 表示 prompt 已被停用。
	ErrPromptDisabled = errors.New("prompt is disabled")
	// ErrVersionNotFound 表示版本不存在或不属于指定 prompt。
	ErrVersionNotFound = errors.New("prompt version not found")
)

// 仍在校验/渲染路径使用的哨兵错误（保留原有符号，便于调用方 errors.Is）。
var (
	// ErrEmptyContent 表示模板正文为空。
	ErrEmptyContent = errors.New("prompt content is empty")
	// ErrUndeclaredVariable 表示模板引用了 variable_keys 未声明的变量。
	ErrUndeclaredVariable = errors.New("variable referenced in template but not declared in variable_keys")
	// ErrInvalidVarKeyType 表示变量类型或声明不合法。
	ErrInvalidVarKeyType = errors.New("invalid variable key type")
	// ErrMissingRequiredVar 表示缺少必填变量。
	ErrMissingRequiredVar = errors.New("missing required variable in prompt_value")
	// ErrEnumValueMismatch 表示取值不在 enum_values 中。
	ErrEnumValueMismatch = errors.New("value not in enum_values list")
	// ErrIntRangeExceeded 表示 int 取值超出 min/max。
	ErrIntRangeExceeded = errors.New("int value out of min/max range")
	// ErrFloatRangeExceeded 表示 float 取值超出 min/max。
	ErrFloatRangeExceeded = errors.New("float value out of min/max range")
	// ErrStringLengthExceeded 表示字符串取值超过 max_length（按 rune 计）。
	ErrStringLengthExceeded = errors.New("string value exceeds max_length")
	// ErrListTooManyItems 表示列表元素数超过 max_items。
	ErrListTooManyItems = errors.New("list exceeds max_items")
	// ErrInvalidValueType 表示取值类型与声明不符。
	ErrInvalidValueType = errors.New("variable value type does not match declared type")
	// ErrTemplateParseFailed 表示 Go template 解析失败。
	ErrTemplateParseFailed = errors.New("failed to parse template content")
	// ErrTemplateRenderFailed 表示 Go template 执行失败。
	ErrTemplateRenderFailed = errors.New("failed to render template")
)

// ValidationError 是可以映射为接口 issues[] 的校验错误。
// Field 定位到 content / variable_keys / 变量名 / 元数据字段；Code 是稳定的机器可读码；
// Message 是给运营看的中文说明。Unwrap 返回对应哨兵错误。
type ValidationError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
	cause   error
}

// NewValidationError 构造一个 ValidationError；cause 可为 nil。
func NewValidationError(field, code, message string, cause error) *ValidationError {
	return &ValidationError{Field: field, Code: code, Message: message, cause: cause}
}

// Error 实现 error。
func (e *ValidationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Field != "" {
		return fmt.Sprintf("%s: %s", e.Field, e.Message)
	}
	return e.Message
}

// Unwrap 返回底层哨兵错误。
func (e *ValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// ValidationError 的 Code 取值。调用方可直接透传到 issues[].code。
const (
	CodeInvalidContent      = "invalid_content"
	CodeTooLarge            = "too_large"
	CodeUnsupportedTemplate = "unsupported_template"
	CodeUndeclaredVariable  = "undeclared_variable"
	CodeInvalidVariable     = "invalid_variable"
	CodeDuplicateVariable   = "duplicate_variable"
	CodeInvalidType         = "invalid_type"
	CodeInvalidEnum         = "invalid_enum"
	CodeInvalidDefault      = "invalid_default"
	CodeRequiredAndDefault  = "required_and_default"
	CodeInvalidRange        = "invalid_range"
	CodeInvalidMaxLength    = "invalid_max_length"
	CodeInvalidMaxItems     = "invalid_max_items"
	CodeMissingRequired     = "missing_required"
	CodeInvalidValueType    = "invalid_value_type"
	CodeEnumMismatch        = "enum_mismatch"
	CodeOutOfRange          = "out_of_range"
	CodeMaxLength           = "max_length"
	CodeMaxItems            = "max_items"
	CodePromptDisabled      = "prompt_disabled"
	CodePromptEnabled       = "prompt_enabled"
	CodePromptNotDeleted    = "prompt_not_deleted"
	CodeInvalidApp          = "invalid_app"
	CodeInvalidGroup        = "invalid_group"
	CodeInvalidKey          = "invalid_key"
	CodeInvalidName         = "invalid_name"
	CodeInvalidDescribe     = "invalid_describe"
)
