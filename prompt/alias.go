package prompt

import (
	"context"

	"github.com/ygpkg/yg-go/prompt/model"
)

// 实体、变量声明与校验错误的便捷别名：调用方可以只 import prompt 包。
type (
	// Prompt 是提示词主记录（= prompt/model.Prompt）。
	Prompt = model.Prompt
	// PromptVersion 是不可变版本快照（= prompt/model.PromptVersion）。
	PromptVersion = model.PromptVersion
	// VarKey 是模板变量声明（= prompt/model.VarKey）。
	VarKey = model.VarKey
	// EnumType 是变量类型枚举（= prompt/model.EnumType）。
	EnumType = model.EnumType
	// ValidationError 是可映射为 issues[] 的校验错误（= prompt/model.ValidationError）。
	ValidationError = model.ValidationError
)

// 变量类型常量别名。
const (
	VarKeyTypeString = model.VarKeyTypeString
	VarKeyTypeInt    = model.VarKeyTypeInt
	VarKeyTypeEnum   = model.VarKeyTypeEnum
	VarKeyTypeBool   = model.VarKeyTypeBool
	VarKeyTypeFloat  = model.VarKeyTypeFloat
	VarKeyTypeList   = model.VarKeyTypeList
)

// 校验错误码别名（issues[].code）。
const (
	CodeInvalidContent      = model.CodeInvalidContent
	CodeTooLarge            = model.CodeTooLarge
	CodeUnsupportedTemplate = model.CodeUnsupportedTemplate
	CodeUndeclaredVariable  = model.CodeUndeclaredVariable
	CodeInvalidVariable     = model.CodeInvalidVariable
	CodeDuplicateVariable   = model.CodeDuplicateVariable
	CodeInvalidType         = model.CodeInvalidType
	CodeInvalidEnum         = model.CodeInvalidEnum
	CodeInvalidDefault      = model.CodeInvalidDefault
	CodeRequiredAndDefault  = model.CodeRequiredAndDefault
	CodeInvalidRange        = model.CodeInvalidRange
	CodeInvalidMaxLength    = model.CodeInvalidMaxLength
	CodeInvalidMaxItems     = model.CodeInvalidMaxItems
	CodeMissingRequired     = model.CodeMissingRequired
	CodeInvalidValueType    = model.CodeInvalidValueType
	CodeEnumMismatch        = model.CodeEnumMismatch
	CodeOutOfRange          = model.CodeOutOfRange
	CodeMaxLength           = model.CodeMaxLength
	CodeMaxItems            = model.CodeMaxItems
	CodePromptDisabled      = model.CodePromptDisabled
	CodePromptEnabled       = model.CodePromptEnabled
	CodePromptNotDeleted    = model.CodePromptNotDeleted
	CodeInvalidApp          = model.CodeInvalidApp
	CodeInvalidGroup        = model.CodeInvalidGroup
	CodeInvalidKey          = model.CodeInvalidKey
	CodeInvalidName         = model.CodeInvalidName
	CodeInvalidDescribe     = model.CodeInvalidDescribe
)

// 校验上限别名。
const (
	MaxContentBytes       = model.MaxContentBytes
	MaxVariableKeysBytes  = model.MaxVariableKeysBytes
	MaxVariables          = model.MaxVariables
	MaxPreviewValuesBytes = model.MaxPreviewValuesBytes
	MaxNameRunes          = model.MaxNameRunes
	MaxDescribeRunes      = model.MaxDescribeRunes
)

// 业务哨兵错误别名。
var (
	ErrPromptConflict      = model.ErrPromptConflict
	ErrUnsupportedTemplate = model.ErrUnsupportedTemplate
	ErrInvalidDefault      = model.ErrInvalidDefault
	ErrPromptTooLarge      = model.ErrPromptTooLarge
	ErrPromptTableMissing  = model.ErrPromptTableMissing
	ErrPromptNotFound      = model.ErrPromptNotFound
	ErrPromptDisabled      = model.ErrPromptDisabled
	ErrVersionNotFound     = model.ErrVersionNotFound
)

// 校验/渲染哨兵错误别名。
var (
	ErrEmptyContent         = model.ErrEmptyContent
	ErrUndeclaredVariable   = model.ErrUndeclaredVariable
	ErrInvalidVarKeyType    = model.ErrInvalidVarKeyType
	ErrMissingRequiredVar   = model.ErrMissingRequiredVar
	ErrEnumValueMismatch    = model.ErrEnumValueMismatch
	ErrIntRangeExceeded     = model.ErrIntRangeExceeded
	ErrFloatRangeExceeded   = model.ErrFloatRangeExceeded
	ErrStringLengthExceeded = model.ErrStringLengthExceeded
	ErrListTooManyItems     = model.ErrListTooManyItems
	ErrInvalidValueType     = model.ErrInvalidValueType
	ErrTemplateParseFailed  = model.ErrTemplateParseFailed
	ErrTemplateRenderFailed = model.ErrTemplateRenderFailed
)

// ValidateVariableKeys 是 model.ValidateVariableKeys 的别名（声明级校验）。
func ValidateVariableKeys(ctx context.Context, content string, keys []VarKey) error {
	return model.ValidateVariableKeys(ctx, content, keys)
}

// ValidatePromptValue 是 model.ValidatePromptValue 的别名（取值级校验）。
func ValidatePromptValue(ctx context.Context, keys []VarKey, values map[string]any) (map[string]any, error) {
	return model.ValidatePromptValue(ctx, keys, values)
}

// ValidateAndRender 是 model.ValidateAndRender 的别名。
func ValidateAndRender(ctx context.Context, content string, keys []VarKey, values map[string]any) (string, error) {
	return model.ValidateAndRender(ctx, content, keys, values)
}

// ExtractVariableNames 是 model.ExtractVariableNames 的别名。
func ExtractVariableNames(content string) ([]string, error) {
	return model.ExtractVariableNames(content)
}

// ParseVariableKeys 是 model.ParseVariableKeys 的别名。
func ParseVariableKeys(ctx context.Context, content string, keys []VarKey) ([]VarKey, error) {
	return model.ParseVariableKeys(ctx, content, keys)
}
