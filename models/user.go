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

type User struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// UserInput это тело запроса на создание или замену пользователя. id принимается,
// чтобы клиент мог прислать его обратно, но что он значит, решает сервер.
type UserInput struct {
	ID    int64  `json:"id,omitempty"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

type ValidationError struct {
	Field  string
	Reason string
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Reason }

// Validate проверяет имя и email. id здесь не проверяется,
// его смысл зависит от операции, и решает обработчик.
func (in UserInput) Validate() error {
	name := strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n < 1 || n > maxNameRunes {
		return &ValidationError{Field: "name", Reason: "must be 1 to 100 characters"}
	}
	if len(in.Email) > maxEmailBytes {
		return &ValidationError{Field: "email", Reason: "too long"}
	}
	addr, err := mail.ParseAddress(in.Email)
	// Сравнение с исходной строкой отсекает `Bob <bob@x.io>`
	// и пробелы по краям, которые ParseAddress принимает.
	if err != nil || addr.Address != in.Email {
		return &ValidationError{Field: "email", Reason: "invalid address"}
	}
	return nil
}

// Normalized возвращает вход в том виде, в каком он хранится: имя
// без пробелов по краям и без id, потому что id назначает сервер.
func (in UserInput) Normalized() UserInput {
	return UserInput{Name: strings.TrimSpace(in.Name), Email: in.Email}
}
