package services

import (
	"errors"
	"sort"
	"sync"

	"go-microservice/models"
)

// ErrNotFound is returned when no user has the requested id.
var ErrNotFound = errors.New("user not found")

// UserService stores users in memory. All methods are safe for concurrent use.
type UserService struct {
	mu     sync.RWMutex
	users  map[int64]models.User
	nextID int64
}

// NewUserService returns an empty UserService; the first id is 1.
func NewUserService() *UserService {
	return &UserService{users: make(map[int64]models.User), nextID: 1}
}

// List returns all users ordered by id. The result is never nil, so it is
// encoded as [] rather than null.
func (s *UserService) List() []models.User {
	s.mu.RLock()
	out := make([]models.User, 0, len(s.users))
	for _, u := range s.users {
		out = append(out, u)
	}
	s.mu.RUnlock()
	// Sorting a private copy keeps it outside the lock.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get returns the user with the given id.
func (s *UserService) Get(id int64) (models.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	u, ok := s.users[id]
	if !ok {
		return models.User{}, ErrNotFound
	}
	return u, nil
}

// Create stores a new user under a freshly assigned id. in.ID is ignored.
func (s *UserService) Create(in models.UserInput) models.User {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := models.User{ID: s.nextID, Name: in.Name, Email: in.Email}
	s.nextID++
	s.users[u.ID] = u
	return u
}

// Update replaces name and email of an existing user.
func (s *UserService) Update(id int64, in models.UserInput) (models.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.users[id]; !ok {
		return models.User{}, ErrNotFound
	}
	u := models.User{ID: id, Name: in.Name, Email: in.Email}
	s.users[id] = u
	return u, nil
}

// Delete removes a user and returns it, so the caller can still use its email.
func (s *UserService) Delete(id int64) (models.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[id]
	if !ok {
		return models.User{}, ErrNotFound
	}
	delete(s.users, id)
	return u, nil
}
