// Command lnreadertui is a terminal-based EPUB library: search bilinovel.net
// for novels, download them as EPUBs, read them locally, and keep per-book
// reading progress.
//
// Besides the interactive TUI it exposes machine-friendly subcommands so
// agents can drive the full loop: search, detail, download, and local book
// management.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image/color"
	"image/png"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	term "github.com/charmbracelet/x/term"

	tea "github.com/charmbracelet/bubbletea"

	"lnreadertui/internal/model"
	"lnreadertui/internal/pipeline"
	"lnreadertui/internal/site"
	"lnreadertui/internal/tui"
)

// version is stamped at build time via -ldflags "-X main.version=<ver>".
var version = "dev"

// activeDataDir is the --data-dir value, remembered for helpers that need it.
var activeDataDir string

// dataDir returns the library directory this run uses.
func dataDir() string { return activeDataDir }

func main() {
	dataDirFlag := flag.String("data-dir", defaultDataDir(),
		"directory for the library index and imported books")
	importFlag := flag.String("import", "",
		"legacy: import .epub/.txt files (or a directory) at startup, then exit")
	versionFlag := flag.Bool("version", false, "print version and exit")
	flag.Usage = usage
	flag.Parse()

	if *versionFlag {
		fmt.Printf("lnreadertui %s\n", version)
		return
	}

	// Legacy one-shot import flag.
	if *importFlag != "" {
		store, err := model.Open(*dataDirFlag)
		if err != nil {
			fatal(err)
		}
		if err := runImport(store, []string{*importFlag}, false); err != nil {
			fatal(err)
		}
		return
	}

	activeDataDir = *dataDirFlag

	args := flag.Args()
	if len(args) == 0 {
		if !isTerminal(os.Stdout) {
			fmt.Fprintln(os.Stderr,
				"lnreadertui: interactive mode requires a VT terminal; use a subcommand (search|detail|download|books|import) or --help")
			return
		}
		store, err := model.Open(*dataDirFlag)
		if err != nil {
			fatal(err)
		}
		dl, err := site.NewDownloader()
		if err != nil {
			fatal(err)
		}
		p := tui.New(store, dl, *dataDirFlag)
		if err := runBubbletea(p); err != nil {
			fatal(err)
		}
		return
	}

	store, err := model.Open(*dataDirFlag)
	if err != nil {
		fatal(err)
	}

	switch args[0] {
	case "search":
		cmd := flag.NewFlagSet("search", flag.ExitOnError)
		asJSON := cmd.Bool("json", false, "print JSON instead of readable text")
		code := cmd.String("code", "", "captcha answer to submit with --challenge")
		challenge := cmd.String("challenge", "", "challenge id a previous run reported")
		_ = cmd.Parse(reorderMixedFlags(cmd, args[1:]))
		query := strings.Join(cmd.Args(), " ")
		if query == "" {
			fatal(fmt.Errorf("usage: lnreadertui search <query> [--json] [--code CODE --challenge ID]"))
		}
		runSearch(query, *asJSON, *code, *challenge)

	case "detail":
		cmd := flag.NewFlagSet("detail", flag.ExitOnError)
		asJSON := cmd.Bool("json", false, "print JSON instead of readable text")
		_ = cmd.Parse(reorderMixedFlags(cmd, args[1:]))
		key := strings.Join(cmd.Args(), " ")
		if key == "" {
			fatal(fmt.Errorf("usage: lnreadertui detail <query|novel-id|url> [--json]"))
		}
		runDetail(key, *asJSON)

	case "download":
		cmd := flag.NewFlagSet("download", flag.ExitOnError)
		asJSON := cmd.Bool("json", false, "print JSON instead of readable text")
		out := cmd.String("out", "", "write the EPUB here instead of the library")
		_ = cmd.Parse(reorderMixedFlags(cmd, args[1:]))
		key := strings.Join(cmd.Args(), " ")
		if key == "" {
			fatal(fmt.Errorf("usage: lnreadertui download <query|novel-id|url> [--out PATH] [--json]"))
		}
		runDownload(store, filepath.Dir(*dataDirFlag), key, *out, *asJSON)

	case "books":
		cmd := flag.NewFlagSet("books", flag.ExitOnError)
		asJSON := cmd.Bool("json", false, "print JSON instead of readable text")
		_ = cmd.Parse(reorderMixedFlags(cmd, args[1:]))
		sub := cmd.Arg(0)
		var key string
		if rest := cmd.Args(); len(rest) > 1 {
			key = strings.Join(rest[1:], " ")
		}
		runBooks(store, sub, key, *asJSON)

	case "update":
		cmd := flag.NewFlagSet("update", flag.ExitOnError)
		asJSON := cmd.Bool("json", false, "print JSON instead of readable text")
		_ = cmd.Parse(reorderMixedFlags(cmd, args[1:]))
		key := strings.Join(cmd.Args(), " ")
		if key == "" {
			fatal(fmt.Errorf("usage: lnreadertui update <id|title> [--json]"))
		}
		runUpdate(store, key, *asJSON)

	case "import":
		cmd := flag.NewFlagSet("import", flag.ExitOnError)
		asJSON := cmd.Bool("json", false, "print JSON instead of readable text")
		_ = cmd.Parse(reorderMixedFlags(cmd, args[1:]))
		if len(cmd.Args()) == 0 {
			fatal(fmt.Errorf("usage: lnreadertui import <path...>"))
		}
		if err := runImport(store, cmd.Args(), *asJSON); err != nil {
			fatal(err)
		}

	default:
		usage()
		os.Exit(2)
	}
}

// isTerminal reports whether f is a terminal device. The bubbletea TUI cannot
// run in headless contexts (CI sandboxes, piped output): opening a TTY fails
// and the process exits non-zero, which breaks headless launch probes.
func isTerminal(f *os.File) bool {
	return term.IsTerminal(f.Fd())
}

// reorderMixedFlags lets flags appear anywhere on the command line (not just
// before the positional args, which is Go's default).
func reorderMixedFlags(fs *flag.FlagSet, args []string) []string {
	needsValue := map[string]bool{} // true: next arg is the flag's value
	known := map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) {
		bv, ok := f.Value.(interface{ IsBoolFlag() bool })
		isBool := ok && bv.IsBoolFlag()
		needsValue["--"+f.Name] = !isBool
		known["--"+f.Name] = true
		if len(f.Name) == 1 {
			needsValue["-"+f.Name] = !isBool
			known["-"+f.Name] = true
		}
	})
	var pre, post []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if name, _, hasEq := strings.Cut(a, "="); hasEq && known[name] {
			pre = append(pre, a)
			continue
		}
		if needsValue[a] {
			pre = append(pre, a)
			if i+1 < len(args) {
				pre = append(pre, args[i+1])
				i++
			}
			continue
		}
		if known[a] { // boolean flag
			pre = append(pre, a)
			continue
		}
		post = append(post, a)
	}
	return append(pre, post...)
}

func usage() {
	fmt.Fprint(os.Stderr, `Usage of lnreadertui:

  lnreadertui [flags]                     start the interactive TUI
  lnreadertui search <query> [--json]     search bilinovel.net
  lnreadertui detail <query|id|url> [--json]
                                          book detail incl. volumes & chapters
  lnreadertui download <query|id|url> [--out PATH] [--json]
                                          download a novel as EPUB; the book is
                                          registered in the library unless --out
                                          is given (runs in the foreground,
                                          cancel with Ctrl+C)
  lnreadertui books list [--json]         list local books with progress
  lnreadertui books show <id|title>       show one local book
  lnreadertui books delete <id|title>     delete a local book (+file)
  lnreadertui books reset <id|title>      reset reading progress
  lnreadertui update <id|title> [--json]  append newly published chapters of a downloaded book
  lnreadertui import <path...> [--json]   import .epub/.txt files or directories

Flags:
  -data-dir string   library directory (default `+defaultDataDir()+`)
  -import string     legacy one-shot import
`)
}

// runBubbletea is a seam for tests.
var runBubbletea = func(p *tui.App) error {
	return runApp(p)
}

// runApp wraps the bubbletea program; separated so tests can stub it.
var runApp = func(p *tui.App) error {
	prog := tea.NewProgram(p, tea.WithAltScreen(), tea.WithMouseCellMotion())
	_, err := prog.Run()
	return err
}

// ---------- search ----------

func runSearch(query string, asJSON bool, code, challenge string) {
	ctx := ctxWithInterrupt()
	session, err := site.OpenSession(dataDir())
	if err != nil {
		fatal(err)
	}
	res, err := searchWithSession(ctx, session, query, code, challenge, asJSON)
	session.Close()
	if err != nil {
		fatal(err)
	}
	if res == nil {
		// The question was reported to the caller (JSON) or answered by a human.
		return
	}
	if asJSON {
		printJSON(res)
		return
	}
	if res.Total == 0 {
		fmt.Println("no results")
		return
	}
	if res.Suggestion != "" {
		fmt.Printf("did you mean: %s\n", res.Suggestion)
	}
	for i, b := range res.Books {
		fmt.Printf("%d. %s\n   %s | %s | ★%s | %s\n   %s\n",
			i+1, b.Title, b.Author, b.Status, b.Rating, b.URL, oneLine(b.Description))
	}
}

// searchSession is the part of site.Session the CLI drives; a test can stand in
// for the network.
type searchSession interface {
	site.Searcher
	Verify(ctx context.Context, code string) (*site.Result, error)
	CaptchaPNG(ctx context.Context) ([]byte, error)
	Resume(keyword, id string)
	Close()
}

// challengePayload is the JSON shape a panel renders when search needs a human.
type challengePayload struct {
	NeedsChallenge bool   `json:"needsChallenge"`
	Query          string `json:"query"`
	Challenge      string `json:"challenge"`
	Message        string `json:"message"`
	CaptchaPNG     string `json:"captchaPng,omitempty"`
}

// searchWithSession drives search to completion: it answers an existing
// challenge, asks a human for the code when stdin is a terminal, or reports the
// challenge as JSON for a UI to render. A nil result with a nil error means the
// caller was told to take over.
func searchWithSession(ctx context.Context, session searchSession, query, code, challenge string,
	asJSON bool) (*site.Result, error) {

	if challenge != "" {
		session.Resume(query, challenge)
		if strings.TrimSpace(code) == "" {
			return nil, fmt.Errorf("--challenge needs --code (the four characters in the image)")
		}
		res, err := session.Verify(ctx, code)
		if err != nil && asJSON {
			return nil, reportChallenge(ctx, session, err)
		}
		// A successful answer is the result: it must reach the caller, or the
		// panel sees an empty stdout and reports a broken CLI.
		return res, err
	}

	res, err := site.SearchWith(ctx, session, query)
	var captcha *site.ChallengeError
	if !errors.As(err, &captcha) {
		return res, err
	}

	// A captcha answered by the caller in the same run (panel, scripts).
	if strings.TrimSpace(code) != "" {
		res, verifyErr := session.Verify(ctx, code)
		if verifyErr != nil && asJSON {
			return nil, reportChallenge(ctx, session, verifyErr)
		}
		return res, verifyErr
	}

	png, imgErr := session.CaptchaPNG(ctx)
	if asJSON {
		payload := challengePayload{
			NeedsChallenge: true, Query: query, Challenge: captcha.ID, Message: captcha.Message,
		}
		if imgErr == nil {
			payload.CaptchaPNG = base64.StdEncoding.EncodeToString(png)
		}
		printJSON(payload)
		return nil, nil
	}
	if !term.IsTerminal(os.Stdin.Fd()) {
		return nil, fmt.Errorf("%w\nrun it again with --code CODE --challenge %s after reading the image, "+
			"or run `lnreadertui search` in a terminal", err, captcha.ID)
	}
	reader := bufio.NewReader(os.Stdin)
	for attempt := 0; attempt < 3; attempt++ {
		png, imgErr := session.CaptchaPNG(ctx)
		if imgErr == nil {
			if path, pathErr := writeCaptcha(png); pathErr == nil {
				fmt.Printf("站点要求验证码（%s）。图片已保存到 %s\n", captcha.Message, path)
			}
			fmt.Println(renderCaptchaANSI(png))
		}
		fmt.Printf("验证码（4 位，回车提交）> ")
		line, readErr := reader.ReadString('\n')
		if readErr != nil && strings.TrimSpace(line) == "" {
			return nil, fmt.Errorf("no captcha answer: %w", readErr)
		}
		res, verifyErr := session.Verify(ctx, strings.TrimSpace(line))
		if verifyErr == nil {
			return res, nil
		}
		var next *site.ChallengeError
		if !errors.As(verifyErr, &next) {
			return nil, verifyErr
		}
		captcha = next
		fmt.Println(next.Message)
	}
	return nil, fmt.Errorf("the captcha was rejected three times")
}

// toRGBA converts one image pixel to 8-bit RGB.
func toRGBA(c color.Color) color.RGBA {
	r, g, b, _ := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 255}
}

// reportChallenge prints a challenge as JSON so a UI can render it, and
// returns nil when the error was exactly that. A rejected answer therefore
// exits successfully with a fresh challenge instead of a CLI failure.
func reportChallenge(ctx context.Context, session searchSession, err error) error {
	var captcha *site.ChallengeError
	if !errors.As(err, &captcha) {
		return err
	}
	payload := challengePayload{
		NeedsChallenge: true,
		Query:          captcha.Keyword,
		Challenge:      captcha.ID,
		Message:        captcha.Message,
	}
	if png, imgErr := session.CaptchaPNG(ctx); imgErr == nil {
		payload.CaptchaPNG = base64.StdEncoding.EncodeToString(png)
	}
	printJSON(payload)
	return nil
}

// writeCaptcha stores the captcha PNG so a human can open it, and returns the
// path.
func writeCaptcha(pngBytes []byte) (string, error) {
	file, err := os.CreateTemp("", "lnreadertui-captcha-*.png")
	if err != nil {
		return "", err
	}
	defer file.Close()
	if _, err := file.Write(pngBytes); err != nil {
		return "", err
	}
	return file.Name(), nil
}

// renderCaptchaANSI draws the captcha with half-block characters so it can be
// read inside the terminal. Each character cell carries two pixels.
func renderCaptchaANSI(pngBytes []byte) (string, error) {
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return "", err
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	var out strings.Builder
	for y := 0; y+1 < height; y += 2 {
		for x := 0; x < width; x++ {
			top := toRGBA(img.At(bounds.Min.X+x, bounds.Min.Y+y))
			bottom := toRGBA(img.At(bounds.Min.X+x, bounds.Min.Y+y+1))
			fmt.Fprintf(&out, "\x1b[38;2;%d;%d;%dm\x1b[48;2;%d;%d;%dm▀",
				top.R, top.G, top.B, bottom.R, bottom.G, bottom.B)
		}
		out.WriteString("\x1b[0m\n")
	}
	return out.String(), nil
}

// ---------- detail ----------

func runDetail(key string, asJSON bool) {
	ctx := ctxWithInterrupt()
	book, err := resolveNovel(ctx, key)
	if err != nil {
		fatal(err)
	}
	dl, err := site.NewDownloader()
	if err != nil {
		fatal(err)
	}
	id := site.SearchNovelID(book.URL)
	// Id/url lookups skip search metadata; fetch the novel page.
	if book.Title == "" {
		if meta, err := dl.FetchNovel(ctx, id); err == nil {
			book.Title = meta.Title
			book.Author = meta.Author
			book.Description = meta.Description
			book.Status = meta.Status
		}
	}
	volumes, err := dl.FetchCatalog(ctx, id)
	if err != nil {
		fatal(err)
	}
	total := 0
	for _, v := range volumes {
		total += len(v.Chapters)
	}
	if asJSON {
		printJSON(struct {
			site.Book
			TotalChapters int              `json:"totalChapters"`
			Volumes       []site.VolumeRef `json:"volumes"`
		}{book, total, volumes})
		return
	}
	fmt.Printf("%s\n作者: %s | 状态: %s | 评分: %s | 出版社: %s | 标签: %s\n章节数: %d | 卷数: %d\n\n",
		book.Title, book.Author, book.Status, book.Rating, book.Publisher,
		book.Tags, total, len(volumes))
	if book.Description != "" {
		fmt.Printf("简介\n%s\n\n", book.Description)
	}
	for _, v := range volumes {
		fmt.Printf("・ %s — %d 章\n", v.Title, len(v.Chapters))
	}
}

// resolveNovel turns a query / novel id / URL into a search result book.
func resolveNovel(ctx context.Context, key string) (site.Book, error) {
	key = strings.TrimSpace(key)
	if site.SearchNovelID(key) != "" {
		return site.Book{URL: key}, nil
	}
	if isDigits(key) {
		return site.Book{URL: site.NovelURL(key)}, nil
	}
	res, err := site.Search(ctx, key)
	if err != nil {
		return site.Book{}, err
	}
	if res.Total == 0 {
		return site.Book{}, fmt.Errorf("no results for %q", key)
	}
	return res.Books[0], nil
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

// ---------- download ----------

func runDownload(store *model.Store, absDataDir, key, outPath string, asJSON bool) {
	ctx := ctxWithInterrupt()
	book, err := resolveNovel(ctx, key)
	if err != nil {
		fatal(err)
	}
	id := site.SearchNovelID(book.URL)
	if id == "" {
		fatal(fmt.Errorf("cannot extract novel id from %q", book.URL))
	}
	dl, err := site.NewDownloader()
	if err != nil {
		fatal(err)
	}

	if outPath == "" {
		// Temporary staging (same convention as the TUI), then register.
		outDir := filepath.Join(os.TempDir(), "lnreadertui-downloads")
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			fatal(err)
		}
		outPath = filepath.Join(outDir, "cli-"+id+".epub")
		deleteAfter := true
		defer func() {
			if deleteAfter {
				_ = os.Remove(outPath)
			}
		}()
		bundle, err := pipeline.FetchNovel(ctx, dl, id, book.URL,
			func(p pipeline.Progress) { progressLine(&p) }, outPath)
		if err != nil {
			fatal(err)
		}
		reg := "registered in library"
		b, err := store.RegisterDownloaded(outPath, bundle.Title, bundle.Author,
			id, book.URL, len(bundle.Chapters))
		if err != nil {
			fatal(err)
		}
		deleteAfter = true // already copied into the library
		_ = b
		_ = reg
		if asJSON {
			printJSON(struct {
				Title    string `json:"title"`
				Author   string `json:"author"`
				ID       string `json:"id"`
				Chapters int    `json:"chapters"`
				SavedTo  string `json:"savedTo"`
			}{bundle.Title, bundle.Author, b.ID, len(bundle.Chapters), store.FilePath(b)})
			return
		}
		fmt.Printf("saved %q by %q (%d chapters) to library [%s]\n",
			bundle.Title, bundle.Author, len(bundle.Chapters), store.FilePath(b))
		return
	}

	// Explicit output path: just write the EPUB, no library registration.
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		fatal(err)
	}
	bundle, err := pipeline.FetchNovel(ctx, dl, id, book.URL,
		func(p pipeline.Progress) { progressLine(&p) }, outPath)
	if err != nil {
		fatal(err)
	}
	if asJSON {
		printJSON(struct {
			Title    string `json:"title"`
			Author   string `json:"author"`
			Chapters int    `json:"chapters"`
			OutPath  string `json:"outPath"`
		}{bundle.Title, bundle.Author, len(bundle.Chapters), outPath})
		return
	}
	fmt.Printf("saved %q by %q (%d chapters) to %s\n",
		bundle.Title, bundle.Author, len(bundle.Chapters), outPath)
}

// progressLine prints a compact progress line.
func progressLine(p *pipeline.Progress) {
	if p.Err != nil {
		return
	}
	if p.Volume != "" && p.Title != "" && p.Done > 0 {
		fmt.Fprintf(os.Stderr, "\r[%3d/%d] %s · %s       ",
			p.Done, p.Total, p.Volume, p.Title)
		return
	}
	if p.Done > 0 {
		fmt.Fprintf(os.Stderr, "\r[%3d/%d] %s       ", p.Done, p.Total, p.Title)
		return
	}
	fmt.Fprintf(os.Stderr, "\r%s…       ", p.Title)
}

// ---------- books ----------

func runBooks(store *model.Store, sub, key string, asJSON bool) {
	switch sub {
	case "list":
		if asJSON {
			printJSON(store.Books())
			return
		}
		books := store.Books()
		if len(books) == 0 {
			fmt.Println("library is empty")
			return
		}
		for _, b := range books {
			p := b.Progress
			line := fmt.Sprintf("%s | %s | %d chapters", b.ID, b.Title, b.Chapters)
			if p.LastReadAt != "" {
				line += fmt.Sprintf(" | %d/%d | %s %.0f%% | %s",
					p.ChapterIndex+1, b.Chapters, p.ChapterTitle, p.Offset*100, p.LastReadAt)
			} else {
				line += " | unread"
			}
			fmt.Println(line)
		}
	case "show":
		b, err := findBook(store, key)
		if err != nil {
			fatal(err)
		}
		if asJSON {
			printJSON(b)
			return
		}
		p := b.Progress
		fmt.Printf("%s | %s | %s\nfile: %s\n", b.ID, b.Title, b.Author, store.FilePath(b))
		if p.LastReadAt != "" {
			fmt.Printf("progress: %d/%d %s %.0f%% last read %s\n",
				p.ChapterIndex+1, b.Chapters, p.ChapterTitle, p.Offset*100, p.LastReadAt)
		} else {
			fmt.Println("progress: unread")
		}
	case "delete":
		b, err := findBook(store, key)
		if err != nil {
			fatal(err)
		}
		if err := store.Delete(b.ID); err != nil {
			fatal(err)
		}
		if asJSON {
			printJSON(map[string]string{"deleted": b.ID})
			return
		}
		fmt.Printf("deleted %s\n", b.Title)
	case "reset":
		b, err := findBook(store, key)
		if err != nil {
			fatal(err)
		}
		if err := store.ResetProgress(b.ID); err != nil {
			fatal(err)
		}
		if asJSON {
			printJSON(map[string]string{"reset": b.ID})
			return
		}
		fmt.Printf("progress reset: %s\n", b.Title)
	default:
		fatal(fmt.Errorf("usage: lnreadertui books list|show|delete|reset [id|title]"))
	}
}

func findBook(store *model.Store, key string) (*model.Book, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("usage: lnreadertui books show|delete|reset <id|title>")
	}
	if b := store.Find(key); b != nil {
		return b, nil
	}
	// The library id is opaque, so accept the site's novel id too: that is what
	// search results, detail pages, and `download` print for the same book.
	if b := store.FindBySource(key); b != nil {
		return b, nil
	}
	for _, b := range store.Books() {
		if strings.Contains(b.Title, key) {
			return b, nil
		}
	}
	return nil, fmt.Errorf("no book matching %q", key)
}

// ---------- update ----------

func runUpdate(store *model.Store, key string, asJSON bool) {
	b, err := findBook(store, key)
	if err != nil {
		fatal(err)
	}
	if b.SourceID == "" {
		fatal(fmt.Errorf("%q has no online source; only downloaded books can be updated", b.Title))
	}
	ctx := ctxWithInterrupt()
	dl, err := site.NewDownloader()
	if err != nil {
		fatal(err)
	}
	res, err := pipeline.UpdateNovel(ctx, dl, b.SourceID, store.FilePath(b),
		func(p pipeline.Progress) { progressLine(&p) })
	if err != nil {
		fatal(err)
	}
	// Only rewrite the index when the chapter count actually moved: a no-op
	// update should not touch library.json at all.
	if res.NewTotal != b.Chapters {
		if err := store.UpdateBookIndex(b.ID, res.NewTotal, "", ""); err != nil {
			fatal(err)
		}
	}
	if asJSON {
		printJSON(struct {
			Title   string `json:"title"`
			ID      string `json:"id"`
			Added   int    `json:"addedChapters"`
			Total   int    `json:"totalChapters"`
			SavedTo string `json:"savedTo"`
		}{b.Title, b.ID, len(res.AddedChapters), res.NewTotal, store.FilePath(b)})
		return
	}
	if len(res.AddedChapters) == 0 {
		fmt.Printf("%s is up to date (%d chapters)\n", b.Title, res.NewTotal)
		return
	}
	fmt.Printf("updated %s: +%d new chapters (%d total)\n",
		b.Title, len(res.AddedChapters), res.NewTotal)
}

// ---------- import ----------

func runImport(store *model.Store, paths []string, asJSON bool) error {
	var books []*model.Book
	for _, p := range paths {
		bs, err := store.ImportFile(p)
		if err != nil {
			return err
		}
		books = append(books, bs...)
	}
	if asJSON {
		printJSON(books)
		return nil
	}
	for _, b := range books {
		fmt.Printf("imported %s — %s (%d chapters)\n", b.Title, orUnknown(b.Author), b.Chapters)
	}
	return nil
}

// ---------- helpers ----------

// ctxWithInterrupt returns a context cancelled by Ctrl+C (SIGINT) / SIGTERM,
// so CLI downloads cancel cleanly.
func ctxWithInterrupt() context.Context {
	ctx, stop := signal.NotifyContext(context.Background(),
		os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) > 120 {
		s = string([]rune(s)[:120]) + "…"
	}
	return s
}

func orUnknown(s string) string {
	if s == "" {
		return "Unknown"
	}
	return s
}

func defaultDataDir() string {
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "lnreadertui")
	}
	if runtime.GOOS == "windows" {
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			return filepath.Join(la, "lnreadertui")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "data"
	}
	return filepath.Join(home, ".local", "share", "lnreadertui")
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "lnreadertui:", err)
	os.Exit(1)
}
