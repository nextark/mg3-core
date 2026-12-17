package config

import "fmt"

// ConfigError is the single error type produced by the registry.
//
// It records where the failure is (Field) and what the exact gap is (Message).
// The field is a dotted path into the file (e.g. "models.model-chat-6" or
// "personas.model-chat.card_chain") so a caller or operator can open the config
// and see the offending key at a glance; the message states the invariant that
// failed and, where a reference was made, names the entry that does not exist.
// That named gap is the whole contract of INV-config-4.
type ConfigError struct {
	Field   string
	Message string
}

// Error implements the error interface. Field names the location; Message
// states the exact gap.
func (e ConfigError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// newConfigError builds a ConfigError from a location and a message. The
// location is the dotted path into the file; the message is the invariant that
// failed plus any gap name.
func newConfigError(field, message string) ConfigError {
	return ConfigError{Field: field, Message: message}
}
