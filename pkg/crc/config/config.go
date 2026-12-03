package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"sync"

	"github.com/crc-org/crc/v2/pkg/crc/preset"
	"github.com/spf13/cast"
)

const (
	configPropDoesntExistMsg = "Configuration property '%s' does not exist"
	invalidProp              = "Value '%v' for configuration property '%s' is invalid, reason: %s"
	invalidType              = "Type %T for configuration property '%s' is invalid"
)

type ValueChangedFunc func(config *Config, key string, value interface{})

type Config struct {
	storage        RawStorage
	secretStorage  RawStorage
	settingsByName map[string]Setting

	valueChangeNotifiers map[string]ValueChangedFunc

	rwMutex sync.RWMutex
}

func New(storage, secretStorage RawStorage) *Config {
	return &Config{
		storage:              storage,
		secretStorage:        secretStorage,
		settingsByName:       make(map[string]Setting),
		valueChangeNotifiers: map[string]ValueChangedFunc{},
	}
}

// AllConfigs returns all the known configs
// A known config is one which was registered through AddSetting
// - config with a default value
// - config with a value set
// - config with no value set
func (c *Config) AllConfigs() map[string]SettingValue {
	var allConfigs = make(map[string]SettingValue)
	c.rwMutex.RLock()
	defer c.rwMutex.RUnlock()
	for key := range c.settingsByName {
		allConfigs[key] = c.getLocked(key)
	}
	return allConfigs
}

func (c *Config) AllSettings() []Setting {
	var settings []Setting
	c.rwMutex.RLock()
	defer c.rwMutex.RUnlock()
	for _, setting := range c.settingsByName {
		settings = append(settings, setting)
	}
	return settings
}

// AddSetting returns a filled struct of ConfigSetting
// takes the config name and default value as arguments
func (c *Config) AddSetting(name string, defValue interface{}, validationFn ValidationFnType, callbackFn SetFn, help string) {
	c.rwMutex.Lock()
	defer c.rwMutex.Unlock()
	c.settingsByName[name] = Setting{
		Name:         name,
		defaultValue: defValue,
		validationFn: validationFn,
		callbackFn:   callbackFn,
		isSecret:     isUnderlyingTypeSecret(defValue),
		Help:         help,
	}
}

func (c *Config) validate(key string, value interface{}) error {
	c.rwMutex.RLock()
	defer c.rwMutex.RUnlock()
	return c.validateLocked(key, value)
}

// lockedReader gives read access to a Config whose rwMutex is already held
type lockedReader struct {
	c *Config
}

func (r lockedReader) Get(key string) SettingValue {
	return r.c.getLocked(key)
}

// validateLocked must be called with rwMutex held
func (c *Config) validateLocked(key string, value interface{}) error {
	ok, expectedValue := c.settingsByName[key].validationFn(value, lockedReader{c})
	if !ok {
		return fmt.Errorf(invalidProp, value, key, expectedValue)
	}
	return nil
}

// Set sets the value for a given config key
func (c *Config) Set(key string, value interface{}) (string, error) {
	msg, notifyValue, err := func() (string, interface{}, error) {
		c.rwMutex.Lock()
		defer c.rwMutex.Unlock()
		return c.setLocked(key, value)
	}()
	if err != nil {
		return "", err
	}
	// notifiers can access the config, so they must be called without rwMutex held
	c.valueChangeNotify(key, notifyValue)
	return msg, nil
}

// setLocked must be called with rwMutex held for writing
// It returns the message from the setting callback, and the value to pass to
// the change notifier
func (c *Config) setLocked(key string, value interface{}) (string, interface{}, error) {
	setting, ok := c.settingsByName[key]
	if !ok {
		return "", nil, fmt.Errorf(configPropDoesntExistMsg, key)
	}

	if err := c.validateLocked(key, value); err != nil {
		return "", nil, err
	}

	var castValue interface{}
	var err error
	switch setting.defaultValue.(type) {
	case int:
		castValue, err = cast.ToIntE(value)
		if err != nil {
			return "", nil, fmt.Errorf(invalidProp, value, key, err)
		}
	case uint:
		castValue, err = cast.ToUintE(value)
		if err != nil {
			return "", nil, fmt.Errorf(invalidProp, value, key, err)
		}
	case string, Secret:
		castValue = cast.ToString(value)
	case bool:
		castValue, err = cast.ToBoolE(value)
		if err != nil {
			return "", nil, fmt.Errorf(invalidProp, value, key, err)
		}
	case Path:
		path := cast.ToString(value)
		path, err := filepath.Abs(path)
		if err != nil {
			return "", nil, fmt.Errorf(invalidProp, value, key, err)
		}
		castValue = path

	case preset.Preset:
		castValue = cast.ToString(value)
	default:
		return "", nil, fmt.Errorf(invalidType, value, key)
	}

	// Make sure if user try to set same value which
	// is default then just unset the value which
	// anyway make it default and don't update it
	// ~/.crc/crc.json (viper config) file.
	if setting.defaultValue == castValue {
		if err := c.unsetLocked(key); err != nil {
			return "", nil, err
		}
		return setting.callbackFn(key, castValue), nil, nil
	}

	if setting.isSecret {
		if err := c.secretStorage.Set(key, castValue); err != nil {
			return "", nil, err
		}
	} else {
		if err := c.storage.Set(key, castValue); err != nil {
			return "", nil, err
		}
	}

	return setting.callbackFn(key, castValue), value, nil
}

// Unset unsets a given config key
func (c *Config) Unset(key string) (string, error) {
	err := func() error {
		c.rwMutex.Lock()
		defer c.rwMutex.Unlock()
		return c.unsetLocked(key)
	}()
	if err != nil {
		return "", err
	}
	// notifiers can access the config, so they must be called without rwMutex held
	c.valueChangeNotify(key, nil)
	return fmt.Sprintf("Successfully unset configuration property '%s'", key), nil
}

// unsetLocked must be called with rwMutex held for writing
func (c *Config) unsetLocked(key string) error {
	setting, ok := c.settingsByName[key]
	if !ok {
		return fmt.Errorf(configPropDoesntExistMsg, key)
	}
	if setting.isSecret {
		return c.secretStorage.Unset(key)
	}
	return c.storage.Unset(key)
}

func (c *Config) RegisterNotifier(key string, changeNotifier ValueChangedFunc) error {
	c.rwMutex.Lock()
	defer c.rwMutex.Unlock()
	if _, hasKey := c.valueChangeNotifiers[key]; hasKey {
		return fmt.Errorf("Config change notifier already registered for %s", key)
	}

	c.valueChangeNotifiers[key] = changeNotifier

	return nil
}

func (c *Config) valueChangeNotify(key string, value interface{}) {
	c.rwMutex.RLock()
	changeNotifier, hasKey := c.valueChangeNotifiers[key]
	if !hasKey {
		c.rwMutex.RUnlock()
		return
	}
	c.rwMutex.RUnlock()

	// changeNotifier assumes it’s called without any locks taken
	changeNotifier(c, key, value)
}

func (c *Config) Get(key string) SettingValue {
	c.rwMutex.RLock()
	defer c.rwMutex.RUnlock()
	return c.getLocked(key)
}

// getLocked must be called with rwMutex held
func (c *Config) getLocked(key string) SettingValue {
	setting, ok := c.settingsByName[key]
	if !ok {
		return SettingValue{
			Invalid: true,
		}
	}
	var value interface{}
	if setting.isSecret {
		value = c.secretStorage.Get(key)
	} else {
		value = c.storage.Get(key)
	}
	if value == nil {
		value = setting.defaultValue
	}
	var err error
	switch setting.defaultValue.(type) {
	case int:
		value, err = cast.ToIntE(value)
		if err != nil {
			return SettingValue{
				Invalid: true,
			}
		}
	case uint:
		value, err = cast.ToUintE(value)
		if err != nil {
			return SettingValue{
				Invalid: true,
			}
		}
	case string:
		value = cast.ToString(value)
	case Path:
		value = Path(cast.ToString(value))
	case bool:
		value, err = cast.ToBoolE(value)
		if err != nil {
			return SettingValue{
				Invalid: true,
			}
		}
	case preset.Preset:
		value, err = preset.ParsePresetE(cast.ToString(value))
		if err != nil {
			return SettingValue{
				Invalid: true,
			}
		}
	case Secret:
		value, err = toSecret(value)
		if err != nil {
			return SettingValue{
				Invalid: true,
			}
		}
	default:
		return SettingValue{
			Invalid: true,
		}
	}
	return SettingValue{
		Value:     value,
		IsDefault: reflect.DeepEqual(setting.defaultValue, value),
		IsSecret:  isUnderlyingTypeSecret(value),
	}
}

func toSecret(value interface{}) (Secret, error) {
	if isUnderlyingTypeSecret(value) {
		return value.(Secret), nil
	}
	v, err := cast.ToStringE(value)
	if err != nil {
		return Secret(""), err
	}
	return Secret(v), nil
}

func isUnderlyingTypeSecret(value interface{}) bool {
	if _, ok := value.(Secret); ok {
		return true
	}
	return false
}
