// Search sessions handle the site's image-captcha gate.
//
// The search form no longer uses the old Jieqi "search guard" endpoints: a
// search POST now answers with a 验证 (verification) page that asks for the four
// characters in an image, and a correct answer buys 30 minutes without one.
// The image and the challenge it belongs to are bound to the session that
// created them, so a challenge and its answer must share cookies.
//
// A Session wraps one HTTP client for that reason. It also persists the
// cookies, because the CLI's panel path runs the "ask" and the "answer" in two
// processes; the file lives beside the library and is only written while a
// challenge is pending (and deleted once a session is trusted).
package site

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

// Challenge is one pending image-captcha request.
type Challenge struct {
	// Keyword is the query the site wants verified.
	Keyword string
	// ID identifies the challenge image on the site.
	ID string
	// Message is the site's own explanation, when the page carries one (a
	// failed attempt, for example).
	Message string
}

// ChallengeError reports that search needs a human to read a captcha.
type ChallengeError struct{ Challenge }

func (e *ChallengeError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("bilinovel needs the captcha for %q: %s", e.Keyword, e.Message)
	}
	return fmt.Sprintf("bilinovel needs the captcha for %q before it answers", e.Keyword)
}

var (
	challengeIDRe    = regexp.MustCompile(`name="search_challenge" value="([0-9a-f]+)"`)
	challengeKeyRe   = regexp.MustCompile(`name="searchkey" value="([^"]*)"`)
	challengeErrorRe = regexp.MustCompile(`class="error"[^>]*>([^<]*)</`)
)

// detectChallenge returns the captcha a search response asks for, if any.
func detectChallenge(body string) *Challenge {
	m := challengeIDRe.FindStringSubmatch(body)
	if m == nil {
		return nil
	}
	c := &Challenge{ID: m[1]}
	if k := challengeKeyRe.FindStringSubmatch(body); k != nil {
		c.Keyword = htmlUnescape(k[1])
	}
	if e := challengeErrorRe.FindStringSubmatch(body); e != nil {
		c.Message = strings.TrimSpace(htmlUnescape(e[1]))
	}
	return c
}

// htmlUnescape decodes the few entities a form value can contain.
func htmlUnescape(s string) string {
	r := strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'")
	return r.Replace(s)
}

// cookieFile is where a pending session is stored.
const cookieFile = "search-cookies.json"

// siteHost is the host the search session belongs to. Host-only cookies (the
// ones without a Domain attribute, including the site's own verified marker)
// are stored against this host.
const siteHost = "www.bilinovel.net"

// storedCookie is one serialized cookie.
type storedCookie struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Domain   string `json:"domain"`
	Path     string `json:"path"`
	Expires  int64  `json:"expires,omitempty"`
	Secure   bool   `json:"secure,omitempty"`
	HTTPOnly bool   `json:"http_only,omitempty"`
}

// Session is one search conversation: a client whose cookies persist across
// processes so a captcha challenge and its answer stay on the same session.
type Session struct {
	client  tlsclient.HttpClient
	jar     tlsclient.CookieJar
	jarPath string
	pending *Challenge
}

// OpenSession opens (or resumes) a search session. A non-empty dataDir enables
// cookie persistence; an empty one keeps the session in memory only.
func OpenSession(dataDir string) (*Session, error) {
	jar := tlsclient.NewCookieJar()
	s := &Session{}
	if dataDir != "" {
		s.jarPath = filepath.Join(dataDir, cookieFile)
	}
	c, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
		tlsclient.WithClientProfile(profiles.Chrome_146),
		tlsclient.WithForceHttp1(),
		tlsclient.WithTimeoutSeconds(20),
		tlsclient.WithCookieJar(jar),
		tlsclient.WithDefaultHeaders(fhttp.Header{
			"accept-language": {"zh-CN,zh;q=0.9,en;q=0.8,ja;q=0.7"},
			"user-agent":      {searchUA},
		}),
	)
	if err != nil {
		return nil, err
	}
	s.client = c
	s.jar = jar
	s.load()
	return s, nil
}

// Close releases the client, saving the cookies when a challenge is pending.
func (s *Session) Close() {
	if s.pending != nil {
		s.save()
	}
}

// Pending reports the challenge this session is waiting on, if any.
func (s *Session) Pending() *Challenge { return s.pending }

// Resume restores a challenge that a previous process reported, so a second
// process can verify it against the same persisted cookies.
func (s *Session) Resume(keyword, id string) {
	s.pending = &Challenge{Keyword: keyword, ID: id}
}

// load restores serialized cookies into the jar.
func (s *Session) load() {
	if s.jarPath == "" {
		return
	}
	raw, err := os.ReadFile(s.jarPath)
	if err != nil {
		return
	}
	var cookies []storedCookie
	if json.Unmarshal(raw, &cookies) != nil {
		return
	}
	for _, sc := range cookies {
		host := strings.TrimPrefix(sc.Domain, ".")
		if host == "" {
			// Host-only cookie: the jar keys it by the request host.
			host = siteHost
		}
		u := &url.URL{Scheme: "https", Host: host, Path: sc.Path}
		if u.Path == "" {
			u.Path = "/"
		}
		expires := time.Time{}
		if sc.Expires > 0 {
			expires = time.Unix(sc.Expires, 0)
		}
		s.jar.SetCookies(u, []*fhttp.Cookie{{
			Name: sc.Name, Value: sc.Value, Domain: sc.Domain, Path: u.Path,
			Expires: expires, Secure: sc.Secure, HttpOnly: sc.HTTPOnly,
		}})
	}
}

// save serializes the jar so the next process can verify the challenge.
func (s *Session) save() {
	if s.jarPath == "" {
		return
	}
	seen := map[string]bool{}
	var out []storedCookie
	for _, group := range s.jar.GetAllCookies() {
		for _, c := range group {
			key := c.Name + "|" + c.Domain + "|" + c.Path
			if seen[key] {
				continue
			}
			seen[key] = true
			domain := c.Domain
			if domain == "" {
				// Host-only cookie: remember the host it belongs to, or the next
				// process cannot restore it and the challenge dies with the
				// session that asked for it.
				domain = siteHost
			}
			sc := storedCookie{
				Name: c.Name, Value: c.Value, Domain: domain, Path: c.Path,
				Secure: c.Secure, HTTPOnly: c.HttpOnly,
			}
			if !c.Expires.IsZero() {
				sc.Expires = c.Expires.Unix()
			}
			out = append(out, sc)
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return
	}
	temporary := fmt.Sprintf("%s.tmp-%d", s.jarPath, os.Getpid())
	if os.WriteFile(temporary, raw, 0o600) != nil {
		return
	}
	_ = os.Rename(temporary, s.jarPath)
}

// clearCookies drops the persisted session once the site trusts this client.
func (s *Session) clearCookies() {
	s.pending = nil
	if s.jarPath != "" {
		_ = os.Remove(s.jarPath)
	}
}

// Search runs one search POST on this session. A captcha page comes back as a
// *ChallengeError carrying the challenge to answer.
func (s *Session) Search(ctx context.Context, query string) (*Result, error) {
	form := url.Values{"searchkey": {query}}
	resp, body, err := s.post(ctx, form)
	if err != nil {
		return nil, err
	}
	return s.result(query, resp, body)
}

// result turns one search POST response into either results or a challenge.
func (s *Session) result(query string, resp *response, body string) (*Result, error) {
	if resp.StatusCode != 200 || body == "" {
		return nil, errf("bilinovel returned an empty response for the search; "+
			"the site may have changed its anti-bot measures (HTTP %d)", resp.StatusCode)
	}
	if ch := detectChallenge(body); ch != nil {
		if ch.Keyword == "" {
			ch.Keyword = query
		}
		s.pending = ch
		s.save()
		return nil, &ChallengeError{Challenge: *ch}
	}
	// Exact-title matches redirect to the novel page instead of a list.
	if novelURLRe.MatchString(resp.FinalURL) {
		book, ok := parseNovelPage(body, resp.FinalURL)
		if !ok {
			return nil, errf("bilinovel redirected to a novel page that could not be parsed")
		}
		return &Result{Total: 1, Books: []Book{book}}, nil
	}
	return parseResults(body), nil
}

// CaptchaPNG fetches the image of the pending challenge on this session.
func (s *Session) CaptchaPNG(ctx context.Context) ([]byte, error) {
	if s.pending == nil {
		return nil, errf("no captcha is pending")
	}
	u := fmt.Sprintf("%s/checkcode.php?scope=search&module=article&id=%s", BaseURL, url.QueryEscape(s.pending.ID))
	resp, body, err := s.get(ctx, u, map[string]string{
		"accept":  "image/avif,image/webp,image/png,image/*,*/*;q=0.8",
		"referer": SearchURL,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 || len(body) < 100 {
		return nil, errf("the captcha image is unavailable (HTTP %d)", resp.StatusCode)
	}
	return []byte(body), nil
}

// Verify answers the pending challenge and returns the search result.
func (s *Session) Verify(ctx context.Context, code string) (*Result, error) {
	if s.pending == nil {
		return nil, errf("no captcha is pending")
	}
	form := url.Values{
		"searchkey":        {s.pending.Keyword},
		"searchtype":       {"all"},
		"search_challenge": {s.pending.ID},
		// The site's glyphs mix cases: send the answer exactly as read.
		"search_code": {strings.TrimSpace(code)},
	}
	resp, body, err := s.post(ctx, form)
	if err != nil {
		return nil, err
	}
	if ch := detectChallenge(body); ch != nil {
		// The site rejected the answer and issued a fresh challenge.
		if ch.Keyword == "" {
			ch.Keyword = s.pending.Keyword
		}
		if ch.Message == "" {
			ch.Message = "验证码错误或已过期"
		}
		s.pending = ch
		s.save()
		return nil, &ChallengeError{Challenge: *ch}
	}
	result, err := s.result(s.pending.Keyword, resp, body)
	if err != nil {
		return nil, err
	}
	// Trusted for 30 minutes: the session no longer needs a persisted jar.
	s.clearCookies()
	return result, nil
}

// post sends the search form and returns the response and its body.
func (s *Session) post(ctx context.Context, form url.Values) (*response, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := fhttp.NewRequestWithContext(reqCtx, fhttp.MethodPost, SearchURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	req.Header.Set("accept", "text/html,application/xhtml+xml,application/xml;q=0.9")
	req.Header.Set("origin", BaseURL)
	req.Header.Set("referer", SearchURL)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, err := ioReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	final := SearchURL
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL.String()
	}
	return &response{StatusCode: resp.StatusCode, Body: string(body), FinalURL: final}, string(body), nil
}

// get fetches a URL on this session.
func (s *Session) get(ctx context.Context, u string, headers map[string]string) (*response, string, error) {
	page, err := doGet(ctx, s.client, u, headers)
	if err != nil {
		return nil, "", err
	}
	return page, page.Body, nil
}
