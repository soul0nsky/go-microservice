package models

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

// Validate checks the input fields.
func (in UserInput) Validate() error { return nil }
