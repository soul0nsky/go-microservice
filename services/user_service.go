package services

import (
	"errors"
	"sort"
	"sync"

	"go-microservice/models"
)

// ErrNotFound возвращается, когда пользователя с таким id нет.
var ErrNotFound = errors.New("user not found")

// UserService хранит пользователей в памяти. Все
// методы безопасны для конкурентного вызова.
type UserService struct {
	mu     sync.RWMutex
	users  map[int64]models.User
	nextID int64
}

// NewUserService возвращает пустое хранилище, первый id равен 1.
func NewUserService() *UserService {
	return &UserService{users: make(map[int64]models.User), nextID: 1}
}

// List возвращает всех пользователей по возрастанию id. Результат
// никогда не nil, поэтому в JSON он кодируется как [], а не null.
func (s *UserService) List() []models.User {
	s.mu.RLock()
	out := make([]models.User, 0, len(s.users))
	for _, u := range s.users {
		out = append(out, u)
	}
	s.mu.RUnlock()
	// Срез принадлежит только этому вызову, поэтому сортировка идёт вне блокировки.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *UserService) Get(id int64) (models.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	u, ok := s.users[id]
	if !ok {
		return models.User{}, ErrNotFound
	}
	return u, nil
}

// Create сохраняет пользователя под новым id, in.ID игнорируется.
func (s *UserService) Create(in models.UserInput) models.User {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := models.User{ID: s.nextID, Name: in.Name, Email: in.Email}
	s.nextID++
	s.users[u.ID] = u
	return u
}

// Update заменяет имя и email существующего пользователя.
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

// Delete удаляет пользователя и возвращает его, чтобы вызывающий мог взять email.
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
