package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

func pbkdf2(pass, salt []byte, iter int) []byte {
	h := hmac.New(sha256.New, pass)
	h.Write(salt)
	h.Write([]byte{0, 0, 0, 1})
	u := h.Sum(nil)
	out := append([]byte{}, u...)
	for i := 1; i < iter; i++ {
		h.Reset()
		h.Write(u)
		u = h.Sum(u[:0])
		for j := range out {
			out[j] ^= u[j]
		}
	}
	return out
}

func hashPass(p string) string {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		panic(err)
	}
	const it = 210000
	return fmt.Sprintf("pbkdf2$%d$%s$%s", it, hex.EncodeToString(salt), hex.EncodeToString(pbkdf2([]byte(p), salt, it)))
}

func checkPass(hash, p string) bool {
	f := strings.Split(hash, "$")
	if len(f) != 4 {
		return false
	}
	it, _ := strconv.Atoi(f[1])
	salt, _ := hex.DecodeString(f[2])
	want, _ := hex.DecodeString(f[3])
	return it > 0 && len(want) > 0 && subtle.ConstantTimeCompare(pbkdf2([]byte(p), salt, it), want) == 1
}

func tokenKey(t string) string { h := sha256.Sum256([]byte(t)); return hex.EncodeToString(h[:]) }

// limiter — защита от подбора пароля: 10 ошибок за 15 минут
type limiter struct {
	mu sync.Mutex
	m  map[string][]time.Time
}

func (l *limiter) blocked(k string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.m) > 5000 {
		l.m = nil
	}
	var keep []time.Time
	for _, t := range l.m[k] {
		if time.Since(t) < 15*time.Minute {
			keep = append(keep, t)
		}
	}
	if l.m == nil {
		l.m = map[string][]time.Time{}
	}
	if keep == nil {
		delete(l.m, k)
	} else {
		l.m[k] = keep
	}
	return len(keep) >= 10
}
func (l *limiter) fail(k string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string][]time.Time{}
	}
	l.m[k] = append(l.m[k], time.Now())
}
func (l *limiter) ok(k string) { l.mu.Lock(); delete(l.m, k); l.mu.Unlock() }

var passSlots = make(chan struct{}, 2)

type authInfo struct{ token, device, deviceID, client string }

var rxAuth = regexp.MustCompile(`(\w+)="([^"]*)"`)

func readAuth(r *http.Request, q map[string]string) (a authInfo) {
	for _, h := range []string{"Authorization", "X-Emby-Authorization"} {
		for _, m := range rxAuth.FindAllStringSubmatch(r.Header.Get(h), -1) {
			switch strings.ToLower(m[1]) {
			case "token":
				a.token = m[2]
			case "device":
				a.device = m[2]
			case "deviceid":
				a.deviceID = m[2]
			case "client":
				a.client = m[2]
			}
		}
	}
	for _, v := range []string{r.Header.Get("X-Emby-Token"), r.Header.Get("X-MediaBrowser-Token"), q["api_key"], q["apikey"]} {
		if a.token == "" {
			a.token = v
		}
	}
	if a.deviceID == "" {
		a.deviceID = q["deviceid"]
	}
	return
}

// user по токену; копия, чтобы не держать замок
func (a *App) userOf(tok string) *User {
	if tok == "" {
		return nil
	}
	k := tokenKey(tok)
	a.st.mu.RLock()
	t := a.st.d.Tokens[k]
	var u *User
	stale := false
	if t != nil {
		if x := a.st.d.Users[t.UserID]; x != nil && !x.Disabled {
			c := *x
			u = &c
		}
		stale = time.Since(t.Last) > time.Hour
	}
	a.st.mu.RUnlock()
	if u != nil && stale {
		a.st.change(false, func(d *Data) {
			if t := d.Tokens[k]; t != nil {
				t.Last = time.Now()
			}
		})
	}
	return u
}

func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func (a *App) newToken(uid string, i authInfo) string {
	t := newID()
	a.st.change(false, func(d *Data) {
		for k, x := range d.Tokens { // один вход на устройство
			if x.UserID == uid && x.DeviceID == i.deviceID && i.deviceID != "" || time.Since(x.Last) > 365*24*time.Hour {
				delete(d.Tokens, k)
			}
		}
		d.Tokens[tokenKey(t)] = &Token{UserID: uid, Device: i.device, DeviceID: i.deviceID, Client: i.client, Last: time.Now()}
	})
	_ = a.st.save()
	return t
}

func (a *App) authResult(u *User, i authInfo) map[string]any {
	return map[string]any{"User": a.userDto(u), "AccessToken": a.newToken(u.ID, i), "ServerId": a.serverID(),
		"SessionInfo": map[string]any{"Id": newID(), "UserId": u.ID, "UserName": u.Name, "DeviceId": i.deviceID}}
}

func (a *App) login(w http.ResponseWriter, r *http.Request, i authInfo) {
	var b map[string]any
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b) != nil {
		http.Error(w, "bad request", 400)
		return
	}
	get := func(k string) string {
		for x, v := range b {
			if strings.EqualFold(x, k) {
				s, _ := v.(string)
				return s
			}
		}
		return ""
	}
	name, pass := strings.TrimSpace(get("Username")), get("Pw")
	kIP, kU := "ip:"+clientIP(r), "u:"+norm(name)+"|"+clientIP(r)
	if a.lim.blocked(kIP) || a.lim.blocked(kU) {
		http.Error(w, "Слишком много неверных попыток, подождите 15 минут", http.StatusTooManyRequests)
		return
	}
	a.st.mu.RLock()
	var u *User
	for _, x := range a.st.d.Users {
		if norm(x.Name) == norm(name) {
			c := *x
			u = &c
		}
	}
	old := a.st.d.Config.OldServer
	a.st.mu.RUnlock()
	ok := false
	passSlots <- struct{}{}
	switch {
	case u == nil:
		checkPass("pbkdf2$210000$00$00", pass) // одинаковое время ответа
	case u.Disabled:
	case u.Legacy:
		// Перенесённый пользователь: первый раз пароль проверяет старый Jellyfin, дальше — уже этот сервер
		if old != "" {
			if c := newJF(old); c.login(u.Name, pass) == nil {
				ok = true
				h := ""
				if pass != "" {
					h = hashPass(pass)
					a.st.change(false, func(d *Data) {
						if x := d.Users[u.ID]; x != nil {
							x.Pass, x.Legacy = h, false
						}
					})
				}
				c.logout()
			}
		}
	default:
		ok = checkPass(u.Pass, pass)
	}
	<-passSlots
	if !ok {
		a.lim.fail(kIP)
		a.lim.fail(kU)
		http.Error(w, "Неверный логин или пароль", http.StatusUnauthorized)
		return
	}
	a.lim.ok(kIP)
	a.lim.ok(kU)
	logf("Вход: %s (%s, %s)", u.Name, i.device, clientIP(r))
	writeJSON(w, a.authResult(u, i))
}

// ---------- Быстрое подключение ----------

type quick struct {
	code, secret, uid string
	at                time.Time
}

type quicks struct {
	mu sync.Mutex
	m  map[string]*quick
}

func (q *quicks) clean() {
	if q.m == nil {
		q.m = map[string]*quick{}
	}
	for k, v := range q.m {
		if time.Since(v.at) > 10*time.Minute {
			delete(q.m, k)
		}
	}
}

func (a *App) quick(w http.ResponseWriter, r *http.Request, op string, q map[string]string, u *User) {
	a.qc.mu.Lock()
	defer a.qc.mu.Unlock()
	a.qc.clean()
	dto := func(x *quick) map[string]any {
		return map[string]any{"Secret": x.secret, "Code": x.code, "Authenticated": x.uid != "", "DateAdded": x.at.UTC()}
	}
	switch op {
	case "enabled":
		writeJSON(w, true)
	case "initiate":
		if len(a.qc.m) > 200 {
			http.Error(w, "busy", 429)
			return
		}
		n, _ := rand.Int(rand.Reader, big.NewInt(1000000))
		x := &quick{code: fmt.Sprintf("%06d", n), secret: newID() + newID(), at: time.Now()}
		a.qc.m[x.secret] = x
		writeJSON(w, dto(x))
	case "connect":
		if x := a.qc.m[q["secret"]]; x != nil {
			writeJSON(w, dto(x))
			return
		}
		http.NotFound(w, r)
	case "authorize":
		if u == nil {
			http.Error(w, "unauthorized", 401)
			return
		}
		k := "qc:" + u.ID
		if a.lim.blocked(k) {
			http.Error(w, "Слишком много неверных кодов, подождите 15 минут", http.StatusTooManyRequests)
			return
		}
		for _, x := range a.qc.m {
			if x.code == strings.TrimSpace(q["code"]) && x.uid == "" {
				x.uid = u.ID
				a.lim.ok(k)
				logf("Быстрое подключение подтвердил: %s", u.Name)
				writeJSON(w, true)
				return
			}
		}
		a.lim.fail(k)
		http.Error(w, "Такого кода нет или он устарел. Код действует 10 минут.", http.StatusNotFound)
	default:
		http.NotFound(w, r)
	}
}

func (a *App) quickLogin(w http.ResponseWriter, r *http.Request, i authInfo) {
	var b struct{ Secret string }
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b)
	a.qc.mu.Lock()
	a.qc.clean()
	x := a.qc.m[b.Secret]
	if x != nil && x.uid != "" {
		delete(a.qc.m, b.Secret)
	} else {
		x = nil
	}
	a.qc.mu.Unlock()
	if x != nil {
		a.st.mu.RLock()
		u := a.st.d.Users[x.uid]
		var c User
		if u != nil {
			c = *u
		}
		a.st.mu.RUnlock()
		if u != nil && !c.Disabled {
			writeJSON(w, a.authResult(&c, i))
			return
		}
	}
	http.Error(w, "unauthorized", 401)
}

func writeJSON(w http.ResponseWriter, v any) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(b.Len()))
	_, _ = w.Write(b.Bytes())
}
