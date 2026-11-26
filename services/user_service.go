package services

// UserService stores users in memory.
type UserService struct{}

// NewUserService returns an empty UserService.
func NewUserService() *UserService { return &UserService{} }
