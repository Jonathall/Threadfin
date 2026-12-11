package authentication

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"

	"time"
	//"fmt"
	//"log"
)

const tokenLength = 40
const saltLength = 20
const idLength = 10

var tokenValidity int
var database string

var databaseFile = "authentication.json"

var data = make(map[string]interface{})
var tokens = make(map[string]interface{})

var initAuthentication = false

// mu guards every package global above (data, tokens, database,
// tokenValidity, initAuthentication). The package previously had no
// lock at all (C6): concurrent logins inserted into tokens while
// other goroutines iterated or marshaled data, which is a fatal
// concurrent-map error. Rules: mutations and deep-copy snapshots
// happen under mu; JSON marshaling and file writes happen outside
// it; maps crossing the package boundary in either direction are
// deep-copied so callers can never alias the live state. The only
// lock nesting in the program is systemMutex -> mu (webserver auth
// block); this package never calls back into src, so no inversion.
var mu sync.Mutex

// Cookie : cookie
type Cookie struct {
	Name       string
	Value      string
	Path       string
	Domain     string
	Expires    time.Time
	RawExpires string
}

// Framework examples

/*
func main() {
  var err error

  var checkErr = func(err error) {
     log.Println(err)
     os.Exit(0)
  }

  err = Init("", 10)          // Path to save the data, Validity of tokens in minutes | (error)
  if err != nil {
    checkErr(err)
  }


  err = CreateDefaultUser("admin", "123")
  if err != nil {
    checkErr(err)
  }




  err = CreateNewUser("threadfin", "threadfin")          // Username, Password | (error)
  if err != nil {
    checkErr(err)
  }



  err, token := UserAuthentication("threadfin", "threadfin")          // Username, Password | (error, token)
  if err != nil {
    checkErr(err)
  } else {
    fmt.Println("UserAuthentication()")
    fmt.Println("Token:", token)
    fmt.Println("---")
  }

  err, newToken := CheckTheValidityOfTheToken(token)        // Current token | (error, new token)
  if err != nil {
    checkErr(err)
  } else {
    fmt.Println("CheckTheValidityOfTheToken()")
    fmt.Println("New Token:", newToken)
    fmt.Println("---")
  }

  err, userID := GetUserID(newToken)                        // Current token | (error, user id)
  if err != nil {
    checkErr(err)
  } else {
    fmt.Println("GetUserID()")
    fmt.Println("User ID:", userID)
    fmt.Println("---")
  }


  var userData = make(map[string]interface{})
  userData["type"] = "Administrator"
  err = WriteUserData(userID, userData)          // User id, user data | (error)
  if err != nil {
    checkErr(err)
  }

  err, userData = ReadUserData(userID)          // User id | (error, userData)
  if err != nil {
    checkErr(err)
  } else {
    fmt.Println("ReadUserData()")
    fmt.Println("User data:", userData)
    fmt.Println("---")
  }

  err = RemoveUser(userID)
  if err != nil {
    checkErr(err)
  }

}
*/

// Init : databasePath = Path to authentication.json
func Init(databasePath string, validity int) (err error) {
	path := filepath.Dir(databasePath) + string(os.PathSeparator) + databaseFile

	// Check if the database already exists
	if _, err = os.Stat(path); os.IsNotExist(err) {
		// Create an empty database
		var defaults = make(map[string]interface{})
		defaults["dbVersion"] = "1.0"
		defaults["hash"] = "sha256"
		defaults["users"] = make(map[string]interface{})

		if err = writeSnapshot(path, defaults); err != nil {
			return
		}
	}

	// Loading the database into a local map, then swapping it in
	// under the lock: unmarshaling into the live map reused it and
	// kept entries absent from the file.
	loaded, err := loadDatabase(path)
	if err != nil {
		return
	}

	mu.Lock()
	database = path
	data = loaded
	tokenValidity = validity
	initAuthentication = true
	mu.Unlock()
	return nil
}

// CreateDefaultUser = created efault user
func CreateDefaultUser(username, password string) (err error) {
	var defaults = defaultsForNewUser(username, password)

	mu.Lock()
	if err = checkInitLocked(); err != nil {
		mu.Unlock()
		return
	}
	users := usersLocked()
	if len(users) > 0 {
		mu.Unlock()
		err = createError(001)
		return
	}
	users[defaults["_id"].(string)] = defaults
	path, snapshot := snapshotLocked()
	mu.Unlock()

	_ = writeSnapshot(path, snapshot)
	return nil
}

// CreateNewUser : create new user
func CreateNewUser(username, password string) (userID string, err error) {
	var defaults = defaultsForNewUser(username, password)

	mu.Lock()
	if err = checkInitLocked(); err != nil {
		mu.Unlock()
		return
	}

	var checkIfTheUserAlreadyExists = func(username string, userData map[string]interface{}) (err error) {
		var salt = userData["_salt"].(string)
		var loginUsername = userData["_username"].(string)

		if SHA256(username, salt) == loginUsername {
			err = createError(020)
		}

		return
	}

	users := usersLocked()
	for _, userData := range users {
		err = checkIfTheUserAlreadyExists(username, userData.(map[string]interface{}))
		if err != nil {
			mu.Unlock()
			return
		}
	}

	userID = defaults["_id"].(string)
	users[userID] = defaults
	path, snapshot := snapshotLocked()
	mu.Unlock()

	_ = writeSnapshot(path, snapshot)
	return userID, nil
}

// UserAuthentication : user authentication
func UserAuthentication(username, password string) (token string, err error) {
	mu.Lock()
	defer mu.Unlock()

	if err = checkInitLocked(); err != nil {
		return
	}

	var login = func(username, password string, loginData map[string]interface{}) (err error) {
		err = createError(010)

		var salt = loginData["_salt"].(string)
		var loginUsername = loginData["_username"].(string)
		var loginPassword = loginData["_password"].(string)

		if SHA256(username, salt) == loginUsername {
			if SHA256(password, salt) == loginPassword {
				err = nil
			}
		}

		return
	}

	// The scan and the token insert are one critical section: two
	// simultaneous logins previously raced insert-vs-insert in the
	// tokens map. HMAC checks over a handful of users are
	// microseconds; no I/O happens under the lock.
	for id, loginData := range usersLocked() {
		err = login(username, password, loginData.(map[string]interface{}))
		if err == nil {
			token = setTokenLocked(id, "-")
			return
		}
	}

	return
}

// CheckTheValidityOfTheToken : check token
func CheckTheValidityOfTheToken(token string) (newToken string, err error) {
	mu.Lock()
	defer mu.Unlock()

	if err = checkInitLocked(); err != nil {
		return
	}

	err = createError(011)

	if v, ok := tokens[token]; ok {
		var expires = v.(map[string]interface{})["expires"].(time.Time)
		var userID = v.(map[string]interface{})["id"].(string)

		if expires.Sub(time.Now().Local()) < 0 {
			return
		}

		// Check and rotation are atomic: a second concurrent
		// rotation of the same token now fails instead of minting
		// a second valid session.
		newToken = setTokenLocked(userID, token)

		err = nil

	} else {
		return
	}

	return
}

// GetUserID : get user ID
func GetUserID(token string) (userID string, err error) {
	mu.Lock()
	defer mu.Unlock()

	if err = checkInitLocked(); err != nil {
		return
	}

	err = createError(002)

	if v, ok := tokens[token]; ok {
		var expires = v.(map[string]interface{})["expires"].(time.Time)
		userID = v.(map[string]interface{})["id"].(string)

		if expires.Sub(time.Now().Local()) < 0 {
			return
		}

		err = nil
	}

	return
}

// WriteUserData : save user date
func WriteUserData(userID string, userData map[string]interface{}) (err error) {
	// Copy on the way in: storing the caller's map by reference let
	// later caller mutations (and marshals) race the live state.
	copied := deepCopyMap(userData)

	mu.Lock()
	if err = checkInitLocked(); err != nil {
		mu.Unlock()
		return
	}

	err = createError(030)

	if v, ok := usersLocked()[userID].(map[string]interface{}); ok {
		v["data"] = copied
		path, snapshot := snapshotLocked()
		mu.Unlock()
		err = writeSnapshot(path, snapshot)
		return
	}
	mu.Unlock()
	return
}

// ReadUserData : load user date
func ReadUserData(userID string) (userData map[string]interface{}, err error) {
	mu.Lock()
	defer mu.Unlock()

	if err = checkInitLocked(); err != nil {
		return
	}

	err = createError(031)

	if v, ok := usersLocked()[userID].(map[string]interface{}); ok {
		if stored, ok := v["data"].(map[string]interface{}); ok {
			// Copy on the way out: callers mutate and marshal the
			// result outside any lock.
			userData = deepCopyMap(stored)
			err = nil
			return
		}
	}

	return
}

// RemoveUser : remove user
func RemoveUser(userID string) (err error) {
	mu.Lock()
	if err = checkInitLocked(); err != nil {
		mu.Unlock()
		return
	}

	err = createError(032)

	users := usersLocked()
	if _, ok := users[userID]; ok {
		delete(users, userID)
		path, snapshot := snapshotLocked()
		mu.Unlock()
		err = writeSnapshot(path, snapshot)
		return
	}
	mu.Unlock()
	return
}

// SetDefaultUserData : set default user data
func SetDefaultUserData(defaults map[string]interface{}) (err error) {
	copiedDefaults := deepCopyMap(defaults)

	// One critical section for all users and a single persist,
	// instead of GetAllUserData + WriteUserData in a loop (which
	// mutated the live maps through the returned reference and
	// saved once per user).
	mu.Lock()
	if err = checkInitLocked(); err != nil {
		mu.Unlock()
		return
	}

	for _, d := range usersLocked() {
		user, ok := d.(map[string]interface{})
		if !ok {
			continue
		}
		userData, ok := user["data"].(map[string]interface{})
		if !ok {
			userData = make(map[string]interface{})
			user["data"] = userData
		}
		for k, v := range copiedDefaults {
			if _, ok := userData[k]; !ok {
				userData[k] = deepCopyValue(v)
			}
		}
	}
	path, snapshot := snapshotLocked()
	mu.Unlock()

	err = writeSnapshot(path, snapshot)
	return
}

// ChangeCredentials : change credentials
func ChangeCredentials(userID, username, password string) (err error) {
	mu.Lock()
	if err = checkInitLocked(); err != nil {
		mu.Unlock()
		return
	}

	err = createError(032)

	if userData, ok := usersLocked()[userID]; ok {
		var salt = userData.(map[string]interface{})["_salt"].(string)

		if len(username) > 0 {
			userData.(map[string]interface{})["_username"] = SHA256(username, salt)
		}

		if len(password) > 0 {
			userData.(map[string]interface{})["_password"] = SHA256(password, salt)
		}

		path, snapshot := snapshotLocked()
		mu.Unlock()
		err = writeSnapshot(path, snapshot)
		return
	}
	mu.Unlock()
	return
}

// GetAllUserData : get all user data
func GetAllUserData() (allUserData map[string]interface{}, err error) {
	mu.Lock()
	if err = checkInitLocked(); err != nil {
		mu.Unlock()
		return
	}

	if len(data) == 0 {
		var defaults = make(map[string]interface{})
		defaults["dbVersion"] = "1.0"
		defaults["hash"] = "sha256"
		defaults["users"] = make(map[string]interface{})
		data = defaults
		path, snapshot := snapshotLocked()
		allUserData = deepCopyMap(usersLocked())
		mu.Unlock()
		_ = writeSnapshot(path, snapshot)
		return allUserData, nil
	}

	// Deep copy: the caller marshals this outside any lock while
	// other goroutines write users (fatal concurrent-map error).
	allUserData = deepCopyMap(usersLocked())
	mu.Unlock()
	return allUserData, nil
}

// CheckTheValidityOfTheTokenFromHTTPHeader : get token from HTTP header
func CheckTheValidityOfTheTokenFromHTTPHeader(w http.ResponseWriter, r *http.Request) (writer http.ResponseWriter, newToken string, err error) {
	err = createError(011)
	for _, cookie := range r.Cookies() {
		if cookie.Name == "Token" {
			var token string
			token, err = CheckTheValidityOfTheToken(cookie.Value)
			//fmt.Println("T", token, err)
			writer = SetCookieToken(w, token)
			newToken = token
		}
	}
	//fmt.Println(err)
	return
}

// Framework tools

// checkInitLocked reports whether Init has run. Caller holds mu.
func checkInitLocked() (err error) {
	if initAuthentication == false {
		err = createError(000)
	}

	return
}

// usersLocked returns the live users map, creating it if the loaded
// database did not carry one. Caller holds mu and must not let the
// map escape.
func usersLocked() map[string]interface{} {
	users, ok := data["users"].(map[string]interface{})
	if !ok {
		users = make(map[string]interface{})
		data["users"] = users
	}
	return users
}

// snapshotLocked deep-copies the database state for persistence
// outside the lock. Caller holds mu.
func snapshotLocked() (string, map[string]interface{}) {
	return database, deepCopyMap(data)
}

// writeSnapshot marshals and writes a database snapshot. It runs
// outside mu: holding the lock during file I/O would stall every
// login behind a disk write. Two concurrent persists can land out
// of order on disk (the RAM state stays correct and the next save
// rewrites it); that pre-existing persistence risk is unchanged.
func writeSnapshot(path string, snapshot map[string]interface{}) (err error) {
	jsonString, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}

	err = os.WriteFile(path, []byte(jsonString), 0600)
	return
}

func loadDatabase(path string) (loaded map[string]interface{}, err error) {
	jsonString, err := os.ReadFile(path)
	if err != nil {
		return
	}

	loaded = make(map[string]interface{})
	err = json.Unmarshal([]byte(jsonString), &loaded)
	if err != nil {
		return nil, err
	}

	return loaded, nil
}

func deepCopyMap(in map[string]interface{}) map[string]interface{} {
	if in == nil {
		return nil
	}
	out := make(map[string]interface{}, len(in))
	for key, value := range in {
		out[key] = deepCopyValue(value)
	}
	return out
}

func deepCopyValue(value interface{}) interface{} {
	switch v := value.(type) {
	case map[string]interface{}:
		return deepCopyMap(v)
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, element := range v {
			out[i] = deepCopyValue(element)
		}
		return out
	default:
		return value
	}
}

// SHA256 : password + salt = sha256 string
func SHA256(secret, salt string) string {
	key := []byte(secret)
	h := hmac.New(sha256.New, key)
	h.Write([]byte("_remote_db"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func randomString(n int) string {
	const alphanum = "-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789aBcDeFgHiJkLmNoPqRsTuVwXyZ_"

	var bytes = make([]byte, n)
	rand.Read(bytes)
	for i, b := range bytes {
		bytes[i] = alphanum[b%byte(len(alphanum))]
	}
	return string(bytes)
}

func randomID(n int) string {
	const alphanum = "ABCDEFGHJKLMNOPQRSTUVWXYZ0123456789"

	var bytes = make([]byte, n)
	rand.Read(bytes)
	for i, b := range bytes {
		bytes[i] = alphanum[b%byte(len(alphanum))]
	}
	return string(bytes)
}

func createError(errCode int) (err error) {
	var errMsg string
	switch errCode {
	case 000:
		errMsg = "Authentication has not yet been initialized"
	case 001:
		errMsg = "Default user already exists"
	case 002:
		errMsg = "No user id found for this token"
	case 010:
		errMsg = "User authentication failed"
	case 011:
		errMsg = "Session has expired"
	case 020:
		errMsg = "User already exists"
	case 030:
		errMsg = "User data could not be saved"
	case 031:
		errMsg = "User data could not be read"
	case 032:
		errMsg = "User ID was not found"
	}

	err = errors.New(errMsg)
	return
}

func defaultsForNewUser(username, password string) map[string]interface{} {
	var defaults = make(map[string]interface{})
	var salt = randomString(saltLength)
	defaults["_username"] = SHA256(username, salt)
	defaults["_password"] = SHA256(password, salt)
	defaults["_salt"] = salt
	defaults["_id"] = "id-" + randomID(idLength)
	//defaults["_one.time.token"] = randomString(tokenLength)
	defaults["data"] = make(map[string]interface{})

	return defaults
}

// setTokenLocked rotates/inserts a token. Caller holds mu.
func setTokenLocked(id, oldToken string) (newToken string) {
	delete(tokens, oldToken)

loopToken:
	newToken = randomString(tokenLength)
	if _, ok := tokens[newToken]; ok {
		goto loopToken
	}

	var tmp = make(map[string]interface{})
	tmp["id"] = id
	tmp["expires"] = time.Now().Local().Add(time.Minute * time.Duration(tokenValidity))

	tokens[newToken] = tmp

	return
}

func mapToJSON(tmpMap interface{}) string {
	jsonString, err := json.MarshalIndent(tmpMap, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(jsonString)
}

// SetCookieToken : set cookie
func SetCookieToken(w http.ResponseWriter, token string) http.ResponseWriter {
	mu.Lock()
	validity := tokenValidity
	mu.Unlock()
	expiration := time.Now().Add(time.Minute * time.Duration(validity))
	cookie := http.Cookie{Name: "Token", Value: token, Expires: expiration}
	http.SetCookie(w, &cookie)
	return w
}
