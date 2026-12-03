package tui

import (
	"testing"

	"lnreadertui/internal/site"
)

// A captcha answer ends in setResult; the query prompt must come back.
func TestSearchPromptRestoredAfterCaptcha(t *testing.T) {
	v := newSearchView(nil)
	v.showChallenge(&site.Challenge{Keyword: "魔法", ID: "abc"}, nil)
	if v.input.Prompt != "code> " {
		t.Fatalf("challenge prompt = %q", v.input.Prompt)
	}
	v.input.SetValue("3o2d")
	v.setResult(&site.Result{Total: 1, Books: []site.Book{{Title: "魔法少女"}}})
	if v.input.Prompt != "> " {
		t.Fatalf("prompt after results = %q", v.input.Prompt)
	}
	if v.input.Value() != "" {
		t.Fatalf("input kept %q", v.input.Value())
	}
	if v.challenge != nil {
		t.Fatal("challenge not cleared")
	}
	if v.state != searchResults {
		t.Fatalf("state = %v", v.state)
	}
}
