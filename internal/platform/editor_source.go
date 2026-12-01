package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const (
	maxEditorSourceBytes = 512000
	maxSourceReadLines   = 100
	maxSourceGrepMatches = 25
	maxSourceContext     = 3
	// Leave room for line metadata and JSON escaping within the 64 KiB MCP limit.
	maxSourceExcerptBytes = 6 << 10
)

type sourceLine struct {
	Number     int    `json:"number"`
	Text       string `json:"text"`
	Match      bool   `json:"match,omitempty"`
	ByteOffset int    `json:"byte_offset,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

type sourcePage struct {
	Filename  string       `json:"source_filename"`
	Revision  string       `json:"revision"`
	LineCount int          `json:"line_count"`
	Lines     []sourceLine `json:"lines"`
	NextLine  int          `json:"next_line,omitempty"`
}

func savedEditorSource(e *core.RequestEvent, role string) (*core.Record, string, error) {
	svc, err := domainService(e, role)
	if err != nil {
		return nil, "", err
	}
	if svc.GetString("source_filename") == "" {
		return nil, "", e.NotFoundError("Editor source not found.", nil)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	code, err := sealedValue(e.App, svc, "source_code")
	return svc, code, err
}

func editorSourceRevision(svc *core.Record) string {
	// The sealed value changes on source writes, including a revert, and stays stable on unrelated saves.
	sum := sha256.Sum256([]byte(svc.Id + "\x00" + svc.GetString("source_filename") + "\x00" + svc.GetString(sealedColumn("source_code"))))
	return hex.EncodeToString(sum[:])
}

func editorSourcePage(svc *core.Record, lines []string, indexes []int, matches map[int]int, next int) sourcePage {
	page := sourcePage{
		Filename: svc.GetString("source_filename"), Revision: editorSourceRevision(svc),
		LineCount: len(lines), Lines: make([]sourceLine, 0, len(indexes)), NextLine: next,
	}
	budget := maxSourceExcerptBytes / max(1, len(indexes))
	for _, i := range indexes {
		matchAt, matched := matches[i]
		line := editorSourceLine(lines[i], i+1, matchAt, budget)
		line.Match = matched
		page.Lines = append(page.Lines, line)
	}
	return page
}

func editorSourceLine(text string, number, focus, budget int) sourceLine {
	start := 0
	if focus > budget*3/4 {
		start = focus - budget/4
		for !utf8.RuneStart(text[start]) {
			start--
		}
	}
	end := min(len(text), start+budget)
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return sourceLine{
		Number: number, Text: text[start:end], ByteOffset: start,
		Truncated: start != 0 || end < len(text),
	}
}

func editorSourceRange(svc *core.Record, lines []string, from, to int) sourcePage {
	indexes := make([]int, 0, to-from)
	for i := from; i < to; i++ {
		indexes = append(indexes, i)
	}
	next := 0
	if to < len(lines) {
		next = to + 1
	}
	return editorSourcePage(svc, lines, indexes, nil, next)
}

func (p *Platform) readEditorSource(e *core.RequestEvent) error {
	svc, code, err := savedEditorSource(e, "readers")
	if err != nil {
		return err
	}
	query := e.Request.URL.Query()
	start, limit := 1, 50
	if query.Has("start_line") {
		start, err = strconv.Atoi(query.Get("start_line"))
		if err != nil || start < 1 {
			return e.BadRequestError("start_line must be a positive line number.", nil)
		}
	}
	if query.Has("limit") {
		limit, err = strconv.Atoi(query.Get("limit"))
		if err != nil || limit < 1 || limit > maxSourceReadLines {
			return e.BadRequestError("limit must be between 1 and 100 lines.", nil)
		}
	}
	lines := strings.Split(code, "\n")
	from := min(start-1, len(lines))
	return e.JSON(http.StatusOK, editorSourceRange(svc, lines, from, min(from+limit, len(lines))))
}

func (p *Platform) grepEditorSource(e *core.RequestEvent) error {
	svc, code, err := savedEditorSource(e, "readers")
	if err != nil {
		return err
	}
	options := struct {
		Pattern    string `json:"pattern"`
		IgnoreCase bool   `json:"ignore_case"`
		Context    int    `json:"context"`
		StartLine  int    `json:"start_line"`
		EndLine    *int   `json:"end_line"`
		Limit      int    `json:"limit"`
	}{StartLine: 1, Limit: maxSourceGrepMatches}
	if e.BindBody(&options) != nil {
		return e.BadRequestError("Invalid source search parameters.", nil)
	}
	if options.Pattern == "" || len(options.Pattern) > 1024 {
		return e.BadRequestError("Provide a regular expression up to 1024 bytes.", nil)
	}
	if options.StartLine < 1 || (options.EndLine != nil && *options.EndLine < options.StartLine) ||
		options.Limit < 1 || options.Limit > maxSourceGrepMatches || options.Context < 0 || options.Context > maxSourceContext {
		return e.BadRequestError("Use a valid line range, 1–25 matches, and 0–3 lines of context.", nil)
	}
	pattern := options.Pattern
	if options.IgnoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return e.BadRequestError("Invalid regular expression. Use RE2 syntax.", nil)
	}
	lines := strings.Split(code, "\n")
	end := len(lines)
	if options.EndLine != nil {
		end = min(end, *options.EndLine)
	}
	shown := map[int]bool{}
	matches := map[int]int{}
	next := 0
	for i := options.StartLine - 1; i < end; i++ {
		match := re.FindStringIndex(strings.TrimSuffix(lines[i], "\r"))
		if match == nil {
			continue
		}
		if len(matches) == options.Limit {
			next = i + 1
			break
		}
		matches[i] = match[0]
		for j := max(0, i-options.Context); j < min(len(lines), i+options.Context+1); j++ {
			shown[j] = true
		}
	}
	indexes := make([]int, 0, len(shown))
	for i := range shown {
		indexes = append(indexes, i)
	}
	slices.Sort(indexes)
	return e.JSON(http.StatusOK, editorSourcePage(svc, lines, indexes, matches, next))
}

func (p *Platform) replaceEditorSource(e *core.RequestEvent) error {
	svc, code, err := savedEditorSource(e, "writers")
	if err != nil {
		return err
	}
	// The activity middleware owns the transaction for both the source and its event.
	if !e.App.IsTransactional() {
		return e.InternalServerError("Could not start the editor source update.", nil)
	}
	var input struct {
		Revision  string  `json:"revision"`
		OldString string  `json:"old_string"`
		NewString *string `json:"new_string"`
	}
	if e.BindBody(&input) != nil || input.Revision == "" || input.OldString == "" || input.NewString == nil {
		return e.BadRequestError("Provide revision, a nonempty old_string, and new_string (empty to delete).", nil)
	}
	if input.Revision != editorSourceRevision(svc) {
		return e.Error(http.StatusConflict, "Saved source changed. Read it again before editing.", nil)
	}
	index := strings.Index(code, input.OldString)
	if index < 0 {
		return e.BadRequestError("old_string was not found. Read or search the source for the exact text.", nil)
	}
	if strings.Contains(code[index+1:], input.OldString) {
		return e.BadRequestError("old_string matches more than once. Include more surrounding text.", nil)
	}
	size := len(code) - len(input.OldString) + len(*input.NewString)
	if size == 0 || size > maxEditorSourceBytes {
		return e.BadRequestError("Editor source must contain 1 to 512000 bytes.", nil)
	}
	changed := input.OldString != *input.NewString
	if changed {
		code = code[:index] + *input.NewString + code[index+len(input.OldString):]
		svc.SetRaw("source_code", code)
		if err := e.App.Save(svc); err != nil {
			return err
		}
	}
	lines := strings.Split(code, "\n")
	first := strings.Count(code[:index], "\n")
	from := max(0, first-maxSourceContext)
	to := min(len(lines), from+maxSourceReadLines, first+strings.Count(*input.NewString, "\n")+1+maxSourceContext)
	page := editorSourceRange(svc, lines, from, to)
	lineOffset := index - strings.LastIndexByte(code[:index], '\n') - 1
	page.Lines[first-from] = editorSourceLine(lines[first], first+1, lineOffset, maxSourceExcerptBytes/len(page.Lines))
	return e.JSON(http.StatusOK, struct {
		sourcePage
		Changed bool `json:"changed"`
	}{page, changed})
}

// deployedSource returns the editor snapshot used by the service's current release. Release
// source_code is hidden from collection responses so it isn't repeated in deployment lists;
// this narrow endpoint exposes only one authorized service's active snapshot for comparison.
func (p *Platform) deployedSource(e *core.RequestEvent) error {
	svc, err := domainService(e, "readers")
	if err != nil {
		return err
	}
	if svc.GetString("source_filename") == "" {
		return e.NotFoundError("Editor source not found.", nil)
	}
	out := map[string]any{"release": "", "version": 0, "source_filename": "", "source_code": ""}
	releaseID := svc.GetString("release")
	if releaseID == "" {
		return e.JSON(http.StatusOK, out)
	}
	rel, err := e.App.FindRecordById("releases", releaseID)
	if err != nil || rel.GetString("service") != svc.Id {
		return e.NotFoundError("Release not found.", nil)
	}
	out["release"] = rel.Id
	out["version"] = rel.GetInt("version")
	out["source_filename"] = rel.GetString("source_filename")
	// An environment release runs the code of the release it was copied from.
	source := rel
	if tree := releaseTree(rel); tree != "" && tree != rel.Id {
		if rel, err := e.App.FindRecordById("releases", tree); err == nil {
			source = rel
		}
	}
	code, err := sealedValue(e.App, source, "source_code")
	if err != nil {
		return err
	}
	out["source_code"] = code
	return e.JSON(http.StatusOK, out)
}
