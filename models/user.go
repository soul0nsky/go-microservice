package models

import (
	"net/mail"
	"strings"
	"unicode/utf8"
)

const (
	maxNameRunes  = 100
	maxEmailBytes = 254
)

// User is a stored user.
type User struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// UserInput is the request body for creating or replacing a user. The id is
// accepted so a client may send it back, but the server decides what it means.
type UserInput struct {
	ID    int64  `json:"id,omitempty"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// ValidationError names the field that failed validation and why.
type ValidationError struct {
	Field  string
	Reason string
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Reason }

// Validate checks name and email. The id is not checked here: its meaning
// depends on the operation and is decided by the handler.
func (in UserInput) Validate() error {
	name := strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n < 1 || n > maxNameRunes {
		return &ValidationError{Field: "name", Reason: "must be 1 to 100 characters"}
	}
	if len(in.Email) > maxEmailBytes {
		return &ValidationError{Field: "email", Reason: "too long"}
	}
	addr, err := mail.ParseAddress(in.Email)
	// Comparing with the input rejects "Bob <bob@x.io>" and surrounding spaces,
	// which ParseAddress accepts.
	if err != nil || addr.Address != in.Email {
		return &ValidationError{Field: "email", Reason: "invalid address"}
	}
	return nil
}

// Normalized returns the input as it should be stored: the name is trimmed
// and the id is dropped, because the server assigns ids.
func (in UserInput) Normalized() UserInput {
	return UserInput{Name: strings.TrimSpace(in.Name), Email: in.Email}
}
