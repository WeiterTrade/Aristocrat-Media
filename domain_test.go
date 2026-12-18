package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDomainName(t *testing.T) {
	for in, want := range map[string]string{"https://Пример.рф/путь": "xn--e1afmkfd.xn--p1ai", "kino.example.com:8443": "kino.example.com", "bücher.de": "xn--bcher-kva.de", "aristocrat-кино.онлайн": "xn--aristocrat--zljza7bp.xn--80asehdb", "мой-кинотеатр.рф": "xn----8sboldhlmefyvc.xn--p1ai"} {
		if _, g, err := cleanDomain(in); err != nil || g != want {
			t.Errorf("%s: %s %v, нужно %s", in, g, err, want)
		}
	}
	for _, in := range []string{"localhost", "1.2.3.4", "a b.com", "-x.com", "..", "<script>.ru"} {
		if _, g, err := cleanDomain(in); err == nil && g != "" {
			t.Errorf("%s принят: %s", in, g)
		}
	}
}

// TestHTTPS — два домена на одном порту, сертификаты уже лежат в папке
func TestHTTPS(t *testing.T) {
	mk := func(n string) *App {
		st, err := openStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		st.change(false, func(d *Data) { d.Config.ServerName = n })
		return &App{st: st}
	}
	d := newDomains(t.TempDir())
	_ = os.MkdirAll(d.dir, 0o700)
	names := []string{"one.test", "xn--h1alffa9f.xn--p1ai"}
	for _, n := range names {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{n}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(60 * 24 * time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
		if err != nil {
			t.Fatal(err)
		}
		kb, _ := x509.MarshalECPrivateKey(k)
		_ = os.WriteFile(filepath.Join(d.dir, n+".crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
		_ = os.WriteFile(filepath.Join(d.dir, n+".key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	}
	httpPort = 15002
	apps := map[string]*App{names[0]: mk("Один"), names[1]: mk("Два")}
	if err := d.apply(apps, 15443); err != nil {
		t.Fatal(err)
	}
	get := func(addr string) (int, string, string) {
		c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, Dial: func(n, _ string) (net.Conn, error) {
			p := "15443"
			if strings.HasPrefix(addr, "http:") {
				p = "15002"
			}
			return net.Dial(n, "127.0.0.1:"+p)
		}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		r, err := c.Get(addr)
		if err != nil {
			return 0, err.Error(), ""
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		return r.StatusCode, string(b), r.Header.Get("Location")
	}
	if c, b, _ := get("https://one.test:15443/System/Info/Public"); c != 200 || !strings.Contains(b, "Один") {
		t.Error(c, b)
	}
	if c, b, _ := get("https://xn--h1alffa9f.xn--p1ai:15443/System/Info/Public"); c != 200 || !strings.Contains(b, "Два") {
		t.Error(c, b)
	}
	if c, _, l := get("http://one.test/x?a=1"); c != 307 || l != "https://one.test:15443/x?a=1" {
		t.Error(c, l)
	}
	if c, _, _ := get("http://evil.test/"); c != 404 {
		t.Error(c)
	}
	if c, _, _ := get("https://evil.test/"); c != 0 {
		t.Error("чужой домен", c)
	}
	if i := d.info(names[0]); i["ready"] != true || i["error"] != "" {
		t.Error(i)
	}
	if err := d.apply(map[string]*App{}, 15443); err != nil {
		t.Error(err)
	}
	if c, _, _ := get("https://one.test:15443/"); c != 0 {
		t.Error("порт не закрыт")
	}
}
