package site

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"

	fhttp "github.com/bogdanfinn/fhttp"
)

// challengePage is the shape of the site's verification form (trimmed).
const challengePage = `<!DOCTYPE html><html><head><title>搜索验证</title></head><body>
<main><h1>搜索验证</h1>
<p>请输入图片中的验证码，通过后 30 分钟内搜索免验证。</p>
<p>搜索关键词： 魔法</p>
<form method="post" action="">
<input type="hidden" name="searchkey" value="魔法">
<input type="hidden" name="searchtype" value="all">
<input type="hidden" name="search_challenge" value="46981b9f78aa7abb4ee78e5ce7c667a0">
<label for="search_code">验证码</label>
<input id="search_code" name="search_code" maxlength="4" pattern="[A-Za-z0-9]{4}">
<img id="search-captcha" src="/checkcode.php?scope=search&amp;module=article&amp;id=46981b9f78aa7abb4ee78e5ce7c667a0">
<button type="submit">验证并搜索</button>
</form>
<p class="error" role="alert">验证码错误或已过期，请重新输入。</p>
</main></body></html>`

func TestDetectChallenge(t *testing.T) {
	c := detectChallenge(challengePage)
	if c == nil {
		t.Fatal("challenge page not detected")
	}
	if c.ID != "46981b9f78aa7abb4ee78e5ce7c667a0" {
		t.Fatalf("id = %q", c.ID)
	}
	if c.Keyword != "魔法" {
		t.Fatalf("keyword = %q (entities should be decoded)", c.Keyword)
	}
	if c.Message != "验证码错误或已过期，请重新输入。" {
		t.Fatalf("message = %q", c.Message)
	}
	if detectChallenge(`<html><body><ul class="book-list"><li class="book-li"></li></ul></body></html>`) != nil {
		t.Fatal("a result page was mistaken for a challenge")
	}
}

// TestSessionCookiesPersist: a challenge is answered by a second process, so
// the cookies that bind it must survive on disk.
func TestSessionCookiesPersist(t *testing.T) {
	dir := t.TempDir()
	first, err := OpenSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://www.bilinovel.net/")
	first.jar.SetCookies(u, []*fhttp.Cookie{{
		Name: "verify", Value: "abc123", Domain: "www.bilinovel.net", Path: "/",
	}})
	first.pending = &Challenge{Keyword: "魔法", ID: "deadbeef"}
	first.Close()

	path := filepath.Join(dir, cookieFile)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("cookie file not written: %v", err)
	}

	second, err := OpenSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	cookies := second.jar.GetAllCookies()
	found := false
	for _, group := range cookies {
		for _, c := range group {
			if c.Name == "verify" && c.Value == "abc123" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("cookie did not survive the process boundary: %+v", cookies)
	}
}

// TestSessionVerifyWithoutChallenge: verification needs the challenge it
// belongs to; without one the call fails instead of posting blind.
func TestSessionVerifyWithoutChallenge(t *testing.T) {
	s, err := OpenSession(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Verify(t.Context(), "abcd"); err == nil {
		t.Fatal("expected an error without a pending challenge")
	}
}

// TestSessionClearCookiesAfterTrust: once the site trusts the session the jar
// is dropped, so a stale file cannot pin an expired session.
func TestSessionClearCookiesAfterTrust(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.pending = &Challenge{Keyword: "魔法", ID: "cafe"}
	s.save()
	if _, err := os.Stat(filepath.Join(dir, cookieFile)); err != nil {
		t.Fatal("expected a saved session")
	}
	s.clearCookies()
	if _, err := os.Stat(filepath.Join(dir, cookieFile)); !os.IsNotExist(err) {
		t.Fatalf("cookie file still present: %v", err)
	}
}

// TestHostOnlyCookieRoundTrip: the site's verified marker has no Domain
// attribute. Losing it across processes breaks the challenge (the site answers
// every answer with "验证码错误或已过期"), so it must round-trip by host.
func TestHostOnlyCookieRoundTrip(t *testing.T) {
	dir := t.TempDir()
	first, err := OpenSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://" + siteHost + "/")
	first.jar.SetCookies(u, []*fhttp.Cookie{{
		Name: "jieqiSearchVerified_article", Value: "abc123", Path: "/", Secure: true, HttpOnly: true,
	}})
	first.pending = &Challenge{Keyword: "魔法", ID: "deadbeef"}
	first.Close()

	second, err := OpenSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for _, group := range second.jar.GetAllCookies() {
		for _, c := range group {
			if c.Name == "jieqiSearchVerified_article" && c.Value == "abc123" {
				return
			}
		}
	}
	t.Fatalf("host-only cookie lost: %+v", second.jar.GetAllCookies())
}
