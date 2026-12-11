package authentication

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
)

// C6: concurrent logins, token rotations, user-data writes and
// GetAllUserData marshals previously raced on the package maps with
// no lock at all (fatal concurrent-map error). Run with -race.
func TestConcurrentAuthentication(t *testing.T) {
	dir := t.TempDir()
	if err := Init(filepath.Join(dir, "authentication.json"), 10); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := CreateDefaultUser("admin", "secret"); err != nil {
		t.Fatalf("CreateDefaultUser: %v", err)
	}
	token, err := UserAuthentication("admin", "secret")
	if err != nil {
		t.Fatalf("UserAuthentication: %v", err)
	}
	userID, err := GetUserID(token)
	if err != nil {
		t.Fatalf("GetUserID: %v", err)
	}

	var wg sync.WaitGroup
	// Concurrent logins: token map insert vs insert.
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if _, err := UserAuthentication("admin", "secret"); err != nil {
					t.Errorf("concurrent login: %v", err)
					return
				}
			}
		}()
	}
	// Concurrent rotations of independent tokens.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			current, err := UserAuthentication("admin", "secret")
			if err != nil {
				t.Errorf("login for rotation: %v", err)
				return
			}
			for j := 0; j < 50; j++ {
				current, err = CheckTheValidityOfTheToken(current)
				if err != nil {
					t.Errorf("rotation: %v", err)
					return
				}
			}
		}()
	}
	// Writers racing readers/marshals of the user data.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if err := WriteUserData(userID, map[string]interface{}{"level": float64(j)}); err != nil {
					t.Errorf("WriteUserData: %v", err)
					return
				}
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				all, err := GetAllUserData()
				if err != nil {
					t.Errorf("GetAllUserData: %v", err)
					return
				}
				if _, err := json.Marshal(all); err != nil {
					t.Errorf("marshal GetAllUserData: %v", err)
					return
				}
				if _, err := ReadUserData(userID); err != nil {
					t.Errorf("ReadUserData: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Returned maps must be copies: mutating one must not leak into
	// the live state.
	all, err := GetAllUserData()
	if err != nil {
		t.Fatalf("GetAllUserData: %v", err)
	}
	for _, user := range all {
		user.(map[string]interface{})["_username"] = "mutated"
	}
	if _, err := UserAuthentication("admin", "secret"); err != nil {
		t.Errorf("login after mutating returned copy: %v", err)
	}
}
