package main

// Бесплатный сертификат Let's Encrypt — тот же маленький клиент, что в Aristocrat NET.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Переменные — ради проверки на тестовом сервере
var (
	acmeDirectoryURL = "https://acme-v02.api.letsencrypt.org/directory"
	acmeHTTP         = &http.Client{Timeout: 30 * time.Second}
	acmePoll         = 2 * time.Second
)

var oidAcmeIdentifier = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 1, 31}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// acmeClient — минимальный клиент ACME (только то, что нужно для одного имени).
type acmeClient struct {
	key   *ecdsa.PrivateKey
	kid   string
	dir   map[string]any
	nonce string
	hc    *http.Client
}

func (c *acmeClient) jwk() map[string]string {
	size := (c.key.Curve.Params().BitSize + 7) / 8
	x, y := make([]byte, size), make([]byte, size)
	c.key.X.FillBytes(x)
	c.key.Y.FillBytes(y)
	return map[string]string{"crv": "P-256", "kty": "EC", "x": b64(x), "y": b64(y)}
}

// thumbprint — отпечаток ключа учётной записи (RFC 7638): поля по алфавиту, без пробелов.
func (c *acmeClient) thumbprint() string {
	j := c.jwk()
	s := `{"crv":"` + j["crv"] + `","kty":"` + j["kty"] + `","x":"` + j["x"] + `","y":"` + j["y"] + `"}`
	sum := sha256.Sum256([]byte(s))
	return b64(sum[:])
}

func (c *acmeClient) getNonce() error {
	if c.nonce != "" {
		return nil
	}
	u, _ := c.dir["newNonce"].(string)
	resp, err := c.hc.Head(u)
	if err != nil {
		return err
	}
	resp.Body.Close()
	c.nonce = resp.Header.Get("Replay-Nonce")
	if c.nonce == "" {
		return errors.New("ACME: нет nonce")
	}
	return nil
}

// post — запрос JWS (payload nil — POST-as-GET).
func (c *acmeClient) post(url string, payload any) (*http.Response, []byte, error) {
	for attempt := 0; attempt < 3; attempt++ {
		if err := c.getNonce(); err != nil {
			return nil, nil, err
		}
		prot := map[string]any{"alg": "ES256", "nonce": c.nonce, "url": url}
		if c.kid != "" {
			prot["kid"] = c.kid
		} else {
			prot["jwk"] = c.jwk()
		}
		c.nonce = ""
		pb, _ := json.Marshal(prot)
		pl := ""
		if payload != nil {
			b, _ := json.Marshal(payload)
			pl = b64(b)
		}
		signIn := b64(pb) + "." + pl
		h := sha256.Sum256([]byte(signIn))
		r, s, err := ecdsa.Sign(rand.Reader, c.key, h[:])
		if err != nil {
			return nil, nil, err
		}
		sig := make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
		body, _ := json.Marshal(map[string]string{"protected": b64(pb), "payload": pl, "signature": b64(sig)})
		req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/jose+json")
		resp, err := c.hc.Do(req)
		if err != nil {
			return nil, nil, err
		}
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		c.nonce = resp.Header.Get("Replay-Nonce")
		if resp.StatusCode == 400 && bytes.Contains(rb, []byte("badNonce")) {
			continue
		}
		if resp.StatusCode >= 400 {
			return resp, rb, fmt.Errorf("ACME %s: %d %s", url, resp.StatusCode, strings.TrimSpace(string(rb)))
		}
		return resp, rb, nil
	}
	return nil, nil, errors.New("ACME: badNonce")
}

// acmeChallengeCert — временный сертификат проверки tls-alpn-01 (RFC 8737).
func acmeChallengeCert(host, keyAuth string) (*tls.Certificate, error) {
	sum := sha256.Sum256([]byte(keyAuth))
	ext, err := asn1.Marshal(sum[:])
	if err != nil {
		return nil, err
	}
	pk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), DNSNames: []string{host},
		ExtraExtensions: []pkix.Extension{{Id: oidAcmeIdentifier, Critical: true, Value: ext}},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &pk.PublicKey, pk)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: pk}, nil
}

// obtain получает сертификат Let's Encrypt. kind — чем проверять: http-01 (порт 80) или tls-alpn-01 (порт 443)
func (d *domains) obtain(accountKey *ecdsa.PrivateKey, host, kind string) (certPEM, keyPEM []byte, err error) {
	c := &acmeClient{key: accountKey, hc: acmeHTTP}
	resp, err := c.hc.Get(acmeDirectoryURL)
	if err != nil {
		return nil, nil, err
	}
	err = json.NewDecoder(resp.Body).Decode(&c.dir)
	resp.Body.Close()
	if err != nil {
		return nil, nil, err
	}
	str := func(k string) string { s, _ := c.dir[k].(string); return s }
	// учётная запись
	r, _, err := c.post(str("newAccount"), map[string]any{"termsOfServiceAgreed": true})
	if err != nil {
		return nil, nil, err
	}
	c.kid = r.Header.Get("Location")
	// заказ
	r, body, err := c.post(str("newOrder"), map[string]any{"identifiers": []map[string]string{{"type": "dns", "value": host}}})
	if err != nil {
		return nil, nil, err
	}
	orderURL := r.Header.Get("Location")
	var order struct {
		Status         string   `json:"status"`
		Authorizations []string `json:"authorizations"`
		Finalize       string   `json:"finalize"`
		Certificate    string   `json:"certificate"`
	}
	if err := json.Unmarshal(body, &order); err != nil {
		return nil, nil, err
	}
	for _, az := range order.Authorizations {
		_, ab, err := c.post(az, nil)
		if err != nil {
			return nil, nil, err
		}
		var auth struct {
			Status     string `json:"status"`
			Challenges []struct {
				Type, URL, Token string
				Error            struct{ Detail string }
			} `json:"challenges"`
		}
		if err := json.Unmarshal(ab, &auth); err != nil {
			return nil, nil, err
		}
		if auth.Status == "valid" {
			continue
		}
		var chURL, token string
		for _, ch := range auth.Challenges {
			if ch.Type == kind {
				chURL, token = ch.URL, ch.Token
			}
		}
		if chURL == "" {
			return nil, nil, errors.New("Let's Encrypt не предложил нужную проверку")
		}
		keyAuth := token + "." + c.thumbprint()
		cc, err := acmeChallengeCert(host, keyAuth)
		if err != nil {
			return nil, nil, err
		}
		d.mu.Lock()
		d.tokens[token], d.challenge[host] = keyAuth, cc
		d.mu.Unlock()
		defer func() { d.mu.Lock(); delete(d.tokens, token); delete(d.challenge, host); d.mu.Unlock() }()
		if _, _, err := c.post(chURL, map[string]any{}); err != nil {
			return nil, nil, err
		}
		ok := false
		for i := 0; i < 30; i++ {
			time.Sleep(acmePoll)
			_, ab, err := c.post(az, nil)
			if err != nil {
				return nil, nil, err
			}
			_ = json.Unmarshal(ab, &auth)
			if auth.Status == "valid" {
				ok = true
				break
			}
			if auth.Status == "invalid" {
				why := ""
				for _, ch := range auth.Challenges {
					if ch.Error.Detail != "" {
						why = ch.Error.Detail
					}
				}
				port := "80"
				if kind == "tls-alpn-01" {
					port = "443"
				}
				return nil, nil, fmt.Errorf("Let's Encrypt не смог открыть этот домен снаружи через порт %s. Проверьте, что домен указывает на IP сервера и порт открыт у хостинга. Ответ: %s", port, why)
			}
		}
		if !ok {
			return nil, nil, errors.New("Let's Encrypt долго не проверяет сервер")
		}
	}
	// ключ сертификата и запрос (CSR)
	ck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: host}, DNSNames: []string{host}}, ck)
	if err != nil {
		return nil, nil, err
	}
	if _, body, err = c.post(order.Finalize, map[string]string{"csr": b64(csr)}); err != nil {
		return nil, nil, err
	}
	_ = json.Unmarshal(body, &order)
	for i := 0; i < 30 && order.Status != "valid"; i++ {
		if order.Status == "invalid" {
			return nil, nil, errors.New("Let's Encrypt отклонил заказ сертификата")
		}
		time.Sleep(acmePoll)
		if _, body, err = c.post(orderURL, nil); err != nil {
			return nil, nil, err
		}
		_ = json.Unmarshal(body, &order)
	}
	if order.Certificate == "" {
		return nil, nil, errors.New("Let's Encrypt не выдал сертификат")
	}
	_, chain, err := c.post(order.Certificate, nil)
	if err != nil {
		return nil, nil, err
	}
	kb, _ := x509.MarshalECPrivateKey(ck)
	logf("Сертификат Let's Encrypt получен для %s", host)
	return chain, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), nil
}
