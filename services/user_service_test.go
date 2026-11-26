package services

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"go-microservice/models"
)

func userSvcInput(n int) models.UserInput {
	return models.UserInput{Name: fmt.Sprintf("user %d", n), Email: fmt.Sprintf("u%d@example.com", n)}
}

func TestUserService_IDsStartAtOne(t *testing.T) {
	s := NewUserService()
	for want := int64(1); want <= 3; want++ {
		// A client-supplied id must not leak into storage.
		in := userSvcInput(int(want))
		in.ID = 99
		if got := s.Create(in); got.ID != want {
			t.Fatalf("id %d, want %d", got.ID, want)
		}
	}
}

func TestUserService_Basics(t *testing.T) {
	s := NewUserService()
	if got := s.List(); got == nil || len(got) != 0 {
		t.Fatalf("empty list is %#v, want non-nil empty slice", got)
	}
	if _, err := s.Get(1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get on empty: %v", err)
	}
	u := s.Create(userSvcInput(1))
	upd, err := s.Update(u.ID, models.UserInput{Name: "New", Email: "new@example.com"})
	if err != nil || upd.Name != "New" || upd.ID != u.ID {
		t.Fatalf("update: %+v %v", upd, err)
	}
	if _, err := s.Update(42, userSvcInput(2)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing: %v", err)
	}
	del, err := s.Delete(u.ID)
	if err != nil || del.Email != "new@example.com" {
		t.Fatalf("delete: %+v %v", del, err)
	}
	if _, err := s.Delete(u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestStore_ConcurrentAccess(t *testing.T) {
	const workers, ops = 64, 200
	s := NewUserService()
	var created, deleted atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < ops; i++ {
				switch i % 5 {
				case 0, 1:
					u := s.Create(userSvcInput(w*ops + i))
					created.Add(1)
					_, _ = s.Get(u.ID)
				case 2:
					_, _ = s.Update(int64(i+1), userSvcInput(i))
				case 3:
					if _, err := s.Delete(int64(i + 1)); err == nil {
						deleted.Add(1)
					}
				default:
					_ = s.List()
				}
			}
		}(w)
	}
	wg.Wait()

	list := s.List()
	if want := int(created.Load() - deleted.Load()); len(list) != want {
		t.Fatalf("len %d, want created-deleted = %d", len(list), want)
	}
	seen := make(map[int64]bool, len(list))
	for _, u := range list {
		if u.ID < 1 || seen[u.ID] {
			t.Fatalf("bad or duplicate id %d", u.ID)
		}
		seen[u.ID] = true
	}
}
