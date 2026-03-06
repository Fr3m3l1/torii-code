package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const maxFileSize = 100 * 1024 // 100 KB per file

// httpClient has a generous timeout so worker LLM calls never hang forever.
var httpClient = &http.Client{Timeout: 3 * time.Minute}

var codeExts = map[string]bool{
	".vue": true, ".js": true, ".ts": true, ".jsx": true, ".tsx": true,
	".go": true, ".py": true, ".rb": true, ".java": true, ".php": true,
	".html": true, ".css": true, ".scss": true, ".svelte": true,
	".md": true, ".json": true, ".yaml": true, ".yml": true,
}

var skipDirs = map[string]bool{
	"node_modules": true, "vendor": true, "dist": true, "build": true,
	".git": true, "__pycache__": true, ".next": true, ".nuxt": true,
}

type Request struct {
	Action string `json:"action"`
	Input  string `json:"input"`
	ChatID string `json:"chat_id"`
	UserID string `json:"user_id"`
}

type Response struct {
	Output string `json:"output"`
	Error  string `json:"error"`
}

// Params supports two modes:
//   - Direct:  file + instruction           (synchronous, single file)
//   - Project: project + goal               (plan shown first; set confirmed=true to execute)
type Params struct {
	File        string `json:"file"`
	Instruction string `json:"instruction"`
	Project     string `json:"project"`
	Goal        string `json:"goal"`
	Confirmed   bool   `json:"confirmed"` // project mode: false=plan only, true=execute
}

type FileEdit struct {
	File        string `json:"file"`
	Instruction string `json:"instruction"`
}

type orMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type orRequest struct {
	Model    string      `json:"model"`
	Messages []orMessage `json:"messages"`
}

type orResponse struct {
	Choices []struct {
		Message orMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func callLLM(apiKey, model, system, user string) (string, error) {
	body, _ := json.Marshal(orRequest{
		Model: model,
		Messages: []orMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
	})

	req, err := http.NewRequest("POST", "https://openrouter.ai/api/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	var or orResponse
	if err := json.Unmarshal(raw, &or); err != nil {
		return "", fmt.Errorf("decode response: %v", err)
	}
	if or.Error != nil {
		return "", fmt.Errorf("openrouter: %s", or.Error.Message)
	}
	if len(or.Choices) == 0 {
		return "", fmt.Errorf("no choices returned")
	}
	return or.Choices[0].Message.Content, nil
}

func stripFences(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	nl := strings.Index(s, "\n")
	if nl == -1 {
		return s
	}
	s = s[nl+1:]
	if idx := strings.LastIndex(s, "```"); idx != -1 {
		s = strings.TrimRight(s[:idx], "\n")
	}
	return s
}

func editFile(apiKey, model, file, instruction string) (int, int, error) {
	info, err := os.Stat(file)
	if err != nil {
		return 0, 0, fmt.Errorf("stat: %v", err)
	}
	if info.Size() > maxFileSize {
		return 0, 0, fmt.Errorf("file too large (%d bytes)", info.Size())
	}

	src, err := os.ReadFile(file)
	if err != nil {
		return 0, 0, fmt.Errorf("read: %v", err)
	}

	system := "You are a precise code editor. Return ONLY the complete modified file content — no explanations, no markdown fences, no commentary."
	user := fmt.Sprintf("Instruction: %s\n\nFile: %s\n\n%s", instruction, file, string(src))

	result, err := callLLM(apiKey, model, system, user)
	if err != nil {
		return 0, 0, err
	}
	result = stripFences(result)

	if err := os.WriteFile(file, []byte(result), info.Mode()); err != nil {
		return 0, 0, fmt.Errorf("write: %v", err)
	}

	return strings.Count(string(src), "\n") + 1, strings.Count(result, "\n") + 1, nil
}

func collectFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") || skipDirs[name] {
				return filepath.SkipDir
			}
			return nil
		}
		if codeExts[strings.ToLower(filepath.Ext(name))] {
			files = append(files, path)
		}
		return nil
	})
	return files, err
}

// filterByGoal reduces a large file list to only files whose path contains
// keywords extracted from the goal. Falls back to all files if the filter
// would leave fewer than 5 matches (too aggressive).
func filterByGoal(files []string, goal string) []string {
	// Extract lowercase words longer than 3 chars as keywords.
	var keywords []string
	for _, word := range strings.FieldsFunc(strings.ToLower(goal), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		if len(word) > 3 {
			keywords = append(keywords, word)
		}
	}
	if len(keywords) == 0 {
		return files
	}

	var filtered []string
	for _, f := range files {
		lower := strings.ToLower(f)
		for _, kw := range keywords {
			if strings.Contains(lower, kw) {
				filtered = append(filtered, f)
				break
			}
		}
	}
	if len(filtered) < 5 {
		return files // filter was too aggressive, use all
	}
	return filtered
}

func planEdits(apiKey, model, project, goal string, files []string) ([]FileEdit, error) {
	system := `You are a code planning assistant. Given a project path, a goal, and a list of files, identify which files need changes to accomplish the goal.
Return ONLY a JSON array: [{"file": "<absolute path>", "instruction": "<specific edit instruction>"}].
Return [] if no changes are needed. No explanation, no markdown fences.`
	user := fmt.Sprintf("Project: %s\nGoal: %s\n\nAvailable files:\n%s", project, goal, strings.Join(files, "\n"))

	result, err := callLLM(apiKey, model, system, user)
	if err != nil {
		return nil, err
	}
	result = stripFences(result)

	var edits []FileEdit
	if err := json.Unmarshal([]byte(result), &edits); err != nil {
		return nil, fmt.Errorf("parse plan: %v (raw: %.200s)", err, result)
	}
	return edits, nil
}

// planOnly scans the project and returns a human-readable edit plan without
// touching any files. Used for the confirmation step.
func planOnly(apiKey, model, project, goal string) (string, error) {
	files, err := collectFiles(project)
	if err != nil {
		return "", fmt.Errorf("scan project: %v", err)
	}
	if len(files) == 0 {
		return "", fmt.Errorf("no code files found in %s", project)
	}
	if len(files) > 300 {
		files = files[:300]
	}
	files = filterByGoal(files, goal)

	edits, err := planEdits(apiKey, model, project, goal, files)
	if err != nil {
		return "", fmt.Errorf("plan: %v", err)
	}
	if len(edits) == 0 {
		return "No files need changes for this goal.", nil
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Plan for: %s\nProject: %s\n\n%d file(s) to edit:\n", goal, project, len(edits)))
	for i, e := range edits {
		shortName := strings.TrimPrefix(e.File, project+"/")
		sb.WriteString(fmt.Sprintf("\n%d. %s\n   → %s\n", i+1, shortName, e.Instruction))
	}
	sb.WriteString("\nReply with confirmed=true to proceed, or give additional instructions.")
	return sb.String(), nil
}

func sendTelegram(token, chatID, text string) {
	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", token)
	body, _ := json.Marshal(map[string]string{"chat_id": chatID, "text": text})
	client := &http.Client{Timeout: 15 * time.Second}
	client.Post(url, "application/json", bytes.NewReader(body)) //nolint
}

// runWorker is the background project-mode worker.
// It sends Telegram progress messages and runs without any timeout.
func runWorker() {
	project := os.Getenv("TORII_CODE_PROJECT")
	goal := os.Getenv("TORII_CODE_GOAL")
	chatID := os.Getenv("TORII_CODE_CHAT")
	token := os.Getenv("TORII_CODE_TOKEN")
	apiKey := os.Getenv("TORII_OPENROUTER_API_KEY")
	model := os.Getenv("TORII_CODE_MODEL")
	if model == "" {
		model = "anthropic/claude-haiku-4"
	}

	// Catch unexpected panics and report them.
	defer func() {
		if r := recover(); r != nil {
			sendTelegram(token, chatID, fmt.Sprintf("❌ Code worker crashed: %v", r))
		}
	}()

	sendTelegram(token, chatID, "🔍 Scanning "+project+"…")

	files, err := collectFiles(project)
	if err != nil {
		sendTelegram(token, chatID, "❌ Scan failed: "+err.Error())
		return
	}
	if len(files) == 0 {
		sendTelegram(token, chatID, "No code files found in "+project)
		return
	}
	if len(files) > 300 {
		files = files[:300]
	}

	// Filter by goal keywords before sending to the LLM planner.
	filtered := filterByGoal(files, goal)
	sendTelegram(token, chatID, fmt.Sprintf("📋 Planning edits (%d relevant files)…", len(filtered)))

	edits, err := planEdits(apiKey, model, project, goal, filtered)
	if err != nil {
		sendTelegram(token, chatID, "❌ Planning failed: "+err.Error())
		return
	}
	if len(edits) == 0 {
		sendTelegram(token, chatID, "ℹ️ No files need changes for: "+goal)
		return
	}

	// Announce plan
	names := make([]string, len(edits))
	for i, e := range edits {
		names[i] = "  • " + strings.TrimPrefix(e.File, project+"/")
	}
	sendTelegram(token, chatID, fmt.Sprintf("✏️ Editing %d file(s):\n%s", len(edits), strings.Join(names, "\n")))

	// Edit files in parallel (max 4 concurrent LLM calls).
	type editResult struct {
		shortName string
		orig, newL int
		err        error
	}

	const maxConcurrent = 4
	sem := make(chan struct{}, maxConcurrent)
	results := make(chan editResult, len(edits))

	for _, e := range edits {
		sem <- struct{}{}
		go func(fe FileEdit) {
			defer func() { <-sem }()
			orig, newL, err := editFile(apiKey, model, fe.File, fe.Instruction)
			results <- editResult{
				shortName: strings.TrimPrefix(fe.File, project+"/"),
				orig:      orig,
				newL:      newL,
				err:       err,
			}
		}(e)
	}

	var okCount, done int
	var summary strings.Builder
	for done < len(edits) {
		r := <-results
		done++
		if r.err != nil {
			sendTelegram(token, chatID, fmt.Sprintf("[%d/%d] ❌ %s: %v", done, len(edits), r.shortName, r.err))
			summary.WriteString("  ✗ " + r.shortName + ": " + r.err.Error() + "\n")
		} else {
			okCount++
			sendTelegram(token, chatID, fmt.Sprintf("[%d/%d] ✅ %s (%d→%d lines)", done, len(edits), r.shortName, r.orig, r.newL))
			summary.WriteString(fmt.Sprintf("  ✓ %s (%d→%d lines)\n", r.shortName, r.orig, r.newL))
		}
	}

	sendTelegram(token, chatID, fmt.Sprintf("🎉 Done: %d/%d files edited for goal:\n%s\n\nSummary:\n%s",
		okCount, len(edits), goal, strings.TrimRight(summary.String(), "\n")))
}

func respond(r Response) {
	json.NewEncoder(os.Stdout).Encode(r) //nolint
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--worker" {
		runWorker()
		return
	}

	var req Request
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		respond(Response{Error: "decode request: " + err.Error()})
		return
	}

	var p Params
	if err := json.Unmarshal([]byte(req.Input), &p); err != nil {
		respond(Response{Error: "invalid params: " + err.Error()})
		return
	}

	apiKey := os.Getenv("TORII_OPENROUTER_API_KEY")
	if apiKey == "" {
		respond(Response{Error: "TORII_OPENROUTER_API_KEY not set"})
		return
	}

	model := os.Getenv("TORII_CODE_MODEL")
	if model == "" {
		model = "anthropic/claude-haiku-4"
	}

	// ── Direct mode: single file, synchronous ────────────────────────────────
	if p.File != "" {
		if p.Instruction == "" {
			respond(Response{Error: "instruction is required with file"})
			return
		}
		orig, newL, err := editFile(apiKey, model, p.File, p.Instruction)
		if err != nil {
			respond(Response{Error: err.Error()})
			return
		}
		respond(Response{Output: fmt.Sprintf("Done. Wrote %s (%d → %d lines).", p.File, orig, newL)})
		return
	}

	// ── Project mode: plan first, execute only when confirmed ────────────────
	if p.Project == "" || p.Goal == "" {
		respond(Response{Error: "provide either (file + instruction) or (project + goal)"})
		return
	}

	// Stage 1 — plan only (no file changes)
	if !p.Confirmed {
		plan, err := planOnly(apiKey, model, p.Project, p.Goal)
		if err != nil {
			respond(Response{Error: err.Error()})
			return
		}
		respond(Response{Output: plan})
		return
	}

	// Stage 2 — user confirmed, fork background worker

	token := os.Getenv("TORII_TELEGRAM_TOKEN")
	if token == "" {
		respond(Response{Error: "TORII_TELEGRAM_TOKEN not set (required for background progress)"})
		return
	}

	self, err := os.Executable()
	if err != nil {
		respond(Response{Error: "resolve executable: " + err.Error()})
		return
	}

	worker := exec.Command(self, "--worker")
	worker.Env = []string{
		"TORII_CODE_PROJECT=" + p.Project,
		"TORII_CODE_GOAL=" + p.Goal,
		"TORII_CODE_CHAT=" + req.ChatID,
		"TORII_CODE_TOKEN=" + token,
		"TORII_CODE_MODEL=" + model,
		"TORII_OPENROUTER_API_KEY=" + apiKey,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
	}
	worker.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	worker.Stdin = nil
	worker.Stdout = nil
	worker.Stderr = nil

	if err := worker.Start(); err != nil {
		respond(Response{Error: "start worker: " + err.Error()})
		return
	}

	respond(Response{
		Output: fmt.Sprintf("Code edit started in background (PID %d).\nProject: %s\nGoal: %s\n\nYou'll get a Telegram update after each file.", worker.Process.Pid, p.Project, p.Goal),
	})
}
