package main

import (
	"context"
	"testing"

	"lnreadertui/internal/site"
)

// fakeSession stands in for the network: the site either asks for a captcha or
// answers with a result, and a captcha answer is accepted or refused.
type fakeSession struct {
	challenge *site.ChallengeError
	answer    *site.Result
	refused   *site.ChallengeError
	verified  bool
}

func (f *fakeSession) Search(context.Context, string) (*site.Result, error) {
	if f.challenge != nil {
		return nil, f.challenge
	}
	return f.answer, nil
}

func (f *fakeSession) Verify(_ context.Context, code string) (*site.Result, error) {
	f.verified = true
	if f.refused != nil {
		return nil, f.refused
	}
	return f.answer, nil
}

func (f *fakeSession) CaptchaPNG(context.Context) ([]byte, error) {
	return []byte("\x89PNG"), nil
}

func (f *fakeSession) Resume(string, string) {}
func (f *fakeSession) Close()                {}

// A correct captcha answer is the search result. It used to be swallowed: the
// CLI exited 0 with an empty stdout, and the panel reported a broken CLI.
func TestAcceptedCaptchaReturnsResults(t *testing.T) {
	session := &fakeSession{answer: &site.Result{Total: 2, Books: []site.Book{{Title: "魔法少女"}}}}
	res, err := searchWithSession(context.Background(), session, "魔法", "3o2d", "challenge-id", true)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !session.verified {
		t.Fatal("the answer was never submitted")
	}
	if res == nil || res.Total != 2 {
		t.Fatalf("results dropped after a successful answer: %+v", res)
	}
}

// A refused answer is reported as a fresh challenge, still without an error.
func TestRefusedCaptchaIsAChallenge(t *testing.T) {
	session := &fakeSession{
		refused: &site.ChallengeError{Challenge: site.Challenge{Keyword: "魔法", ID: "next", Message: "验证码错误或已过期"}},
	}
	res, err := searchWithSession(context.Background(), session, "魔法", "zzzz", "challenge-id", true)
	if err != nil {
		t.Fatalf("a refused answer must not be a CLI failure: %v", err)
	}
	if res != nil {
		t.Fatalf("expected no results, got %+v", res)
	}
}
