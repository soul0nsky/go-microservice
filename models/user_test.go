package models

import (
	"errors"
	"strings"
	"testing"
)

func TestUserInput_Validate(t *testing.T) {
	longEmail := strings.Repeat("a", 245) + "@example.com" // 257 байт
	cases := []struct {
		name      string
		in        UserInput
		wantField string // пусто, если вход валиден
	}{
		{"ok", UserInput{Name: "Ivan", Email: "ivan@example.com"}, ""},
		{"blank name", UserInput{Name: "   ", Email: "ivan@example.com"}, "name"},
		{"101 runes", UserInput{Name: strings.Repeat("a", 101), Email: "ivan@example.com"}, "name"},
		{"100 cyrillic runes", UserInput{Name: strings.Repeat("я", 100), Email: "ivan@example.com"}, ""},
		{"no at sign", UserInput{Name: "Ivan", Email: "ivan.example.com"}, "email"},
		{"display name", UserInput{Name: "Bob", Email: "Bob <bob@x.io>"}, "email"},
		{"surrounding spaces", UserInput{Name: "Bob", Email: " bob@x.io "}, "email"},
		{"255 bytes", UserInput{Name: "Bob", Email: strings.Repeat("a", 243) + "@example.com"}, "email"},
		{"257 bytes", UserInput{Name: "Bob", Email: longEmail}, "email"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.in.Validate()
			if c.wantField == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("got %v, want *ValidationError", err)
			}
			if ve.Field != c.wantField {
				t.Fatalf("field %q, want %q", ve.Field, c.wantField)
			}
		})
	}
}

func TestValidationError_Message(t *testing.T) {
	err := UserInput{Name: "Ivan", Email: "nope"}.Validate()
	if err == nil || err.Error() != "email: invalid address" {
		t.Fatalf("got %v", err)
	}
}

func TestUserInput_Normalized(t *testing.T) {
	got := UserInput{ID: 7, Name: "  Ivan  ", Email: "ivan@example.com"}.Normalized()
	want := UserInput{Name: "Ivan", Email: "ivan@example.com"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
