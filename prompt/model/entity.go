package model

import (
	"time"

	"gorm.io/gorm"
)

// 表名常量。表名取复数，与 core_files / core_tags / core_rollouts 等项目内其他计数类表一致。
const (
	// TableNamePrompt 是提示词主表表名。
	TableNamePrompt = "core_prompts"
	// TableNamePromptVersion 是提示词版本表表名。
	TableNamePromptVersion = "core_prompt_versions"
)

// EnumType 是 prompt 变量声明中的类型枚举。
type EnumType string

// 支持的变量类型。
const (
	VarKeyTypeString EnumType = "string"
	VarKeyTypeInt    EnumType = "int"
	VarKeyTypeEnum   EnumType = "enum"
	VarKeyTypeBool   EnumType = "bool"
	VarKeyTypeFloat  EnumType = "float"
	VarKeyTypeList   EnumType = "list"
)

// VarKey 声明一个模板变量及其类型、校验规则和默认值。
type VarKey struct {
	Name       string   `json:"name"`
	Type       EnumType `json:"type"`
	Desc       string   `json:"desc"`
	Required   bool     `json:"required"`
	EnumValues []string `json:"enum_values"`
	Default    any      `json:"default"`
	MaxLength  int      `json:"max_length"`
	Min        *int     `json:"min"`
	Max        *int     `json:"max"`
	MaxItems   int      `json:"max_items"`
}

// Prompt 是提示词主记录。
//
// 业务身份由 app + group + key 唯一确定；group / key 是 SQL 保留字，
// 所有查询都必须通过 GORM 的 map / clause 引用列名，不能手写裸 SQL。
// latest_version_id=0 表示从未发布。
type Prompt struct {
	ID              uint           `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	CreatedAt       time.Time      `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt       time.Time      `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt       gorm.DeletedAt `gorm:"column:deleted_at" json:"deleted_at,omitempty"`
	App             string         `gorm:"column:app;type:varchar(64);not null" json:"app"`
	Group           string         `gorm:"column:group;type:varchar(64);not null" json:"group"`
	Key             string         `gorm:"column:key;type:varchar(64);not null" json:"key"`
	Name            string         `gorm:"column:name;type:varchar(128);not null" json:"name"`
	Describe        string         `gorm:"column:describe;type:varchar(255);not null;default:''" json:"describe"`
	LatestVersionID uint           `gorm:"column:latest_version_id;not null;default:0" json:"latest_version_id"`
	Enabled         bool           `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedByUin    uint           `gorm:"column:created_by_uin;not null;default:0" json:"created_by_uin"`
	UpdatedByUin    uint           `gorm:"column:updated_by_uin;not null;default:0" json:"updated_by_uin"`
}

// TableName 返回 Prompt 的表名。
func (Prompt) TableName() string { return TableNamePrompt }

// PromptVersion 是一次内容与变量声明的不可变快照，插入后不修改、不软删。
type PromptVersion struct {
	ID           uint      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	CreatedAt    time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	PromptID     uint      `gorm:"column:prompt_id;not null" json:"prompt_id"`
	Content      string    `gorm:"column:content;type:text;not null" json:"content"`
	VariableKeys []VarKey  `gorm:"column:variable_keys;type:json;not null;serializer:json" json:"variable_keys"`
	CreatedByUin uint      `gorm:"column:created_by_uin;not null;default:0" json:"created_by_uin"`
}

// TableName 返回 PromptVersion 的表名。
func (PromptVersion) TableName() string { return TableNamePromptVersion }

// PromptList 是 Prompt 的切片别名。
type PromptList []Prompt

// PromptVersionList 是 PromptVersion 的切片别名。
type PromptVersionList []PromptVersion
