package config

import "github.com/spf13/cast"

type Storage interface {
	Get(key string) SettingValue
	Set(key string, value interface{}) (string, error)
	Unset(key string) (string, error)
	AllConfigs() map[string]SettingValue
}

type Schema interface {
	AddSetting(name string, defValue interface{}, validationFn ValidationFnType, callbackFn SetFn, help string)
}

type Setting struct {
	Name         string
	defaultValue interface{}
	validationFn ValidationFnType
	callbackFn   SetFn
	isSecret     bool
	Help         string
}

type SettingValue struct {
	Value     interface{}
	Invalid   bool
	IsDefault bool
	IsSecret  bool
}

func (v SettingValue) AsBool() bool {
	return cast.ToBool(v.Value)
}

func (v SettingValue) AsString() string {
	return cast.ToString(v.Value)
}

func (v SettingValue) AsInt() int {
	return cast.ToInt(v.Value)
}

func (v SettingValue) AsUInt() uint {
	return cast.ToUint(v.Value)
}

// ConfigReader gives validation functions read-only access to the config
type ConfigReader interface {
	Get(key string) SettingValue
}

// ValidationFnType takes the value to validate as argument and checks if it is valid.
// Validation functions are called with the Config lock held, so they must
// only access the config through the ConfigReader they are given.
type ValidationFnType func(value interface{}, cfg ConfigReader) (bool, string)
type SetFn func(string, interface{}) string

// RawStorage stores any key-value pair without validation
type RawStorage interface {
	Get(key string) interface{}
	Set(key string, value interface{}) error
	Unset(key string) error
}

// type Path is used for a setting which is a file path
type Path string

func (p Path) String() string {
	return string(p)
}
