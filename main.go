package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() {
	url := flag.String("url", "", "YouTube URL")
	from := flag.String("from", "", "Source subtitle language (e.g. zh-TW, auto). Empty = interactive picker")
	to := flag.String("to", "", "Target subtitle language (e.g. en). Empty = interactive picker")
	outDir := flag.String("out", "output", "Output directory")
	model := flag.String("whisper-model", "small", "faster-whisper model for transcription")
	cookiesFromBrowser := flag.String("cookies-from-browser", "", "yt-dlp browser name for cookies (e.g. firefox, chrome)")
	cookiesFile := flag.String("cookies-file", "", "path to cookies.txt for yt-dlp")
	subLangs := flag.String("sub-langs", "en.*,en", "yt-dlp subtitle languages (avoid 'all' to reduce 429s)")
	flag.Parse()

	if strings.TrimSpace(*url) == "" {
		fmt.Fprintln(os.Stderr, "error: -url is required")
		os.Exit(1)
	}

	if strings.TrimSpace(*from) == "" {
		*from = pickLanguage("Pick source language", "auto")
	}
	if strings.TrimSpace(*to) == "" {
		*to = pickLanguage("Pick target language", "en")
	}

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		fatal(err)
	}

	videoPath, err := downloadWithSubs(*url, *outDir, *cookiesFromBrowser, *cookiesFile, *subLangs)
	if err != nil {
		fatal(err)
	}
	fmt.Println("Downloaded:", videoPath)

	videoDir := filepath.Dir(videoPath)
	subtitlesDir := filepath.Join(videoDir, "subtitles")
	if err := os.MkdirAll(subtitlesDir, 0o755); err != nil {
		fatal(err)
	}

	sourceSRT, err := findBestSourceSRT(videoPath)
	if err != nil {
		fmt.Println("No subtitle found; generating from audio with faster-whisper...")
		sourceSRT, err = transcribe(videoPath, subtitlesDir, *model)
		if err != nil {
			fatal(err)
		}
	}
	fmt.Println("Source subtitle:", sourceSRT)

	sourceBase := strings.TrimSuffix(filepath.Base(sourceSRT), filepath.Ext(sourceSRT))
	enSRT := filepath.Join(subtitlesDir, sourceBase+"."+*to+".srt")
	if err := translateSRTWithPython(sourceSRT, enSRT, *from, *to); err != nil {
		fatal(err)
	}
	fmt.Println("Translated subtitle:", enSRT)
}

func downloadWithSubs(videoURL, outDir, cookiesFromBrowser, cookiesFile, subLangs string) (string, error) {
	if id := extractYouTubeID(videoURL); id != "" {
		if existing := findExistingVideoByID(outDir, id); existing != "" {
			fmt.Println("Video already exists locally, skipping download:", existing)
			return existing, nil
		}
	}

	tpl := filepath.Join(outDir, "%(title).200B [%(id)s]", "%(title).200B [%(id)s].%(ext)s")
	if strings.TrimSpace(subLangs) == "" {
		subLangs = "en.*,en"
	}
	args := []string{
		"--write-subs",
		"--write-auto-subs",
		"--sub-format", "srt",
		"--sub-langs", subLangs,
		"-o", tpl,
		"--print", "after_move:filepath",
	}
	if strings.TrimSpace(cookiesFromBrowser) != "" {
		args = append(args, "--cookies-from-browser", cookiesFromBrowser)
	}
	if strings.TrimSpace(cookiesFile) != "" {
		args = append(args, "--cookies", cookiesFile)
	}
	args = append(args, videoURL)
	cmd := exec.Command("yt-dlp", args...)
	var out bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		// Fallback: download video only if subtitle stage fails (e.g. missing/blocked subtitle langs)
		fallbackArgs := []string{"-o", tpl, "--print", "after_move:filepath"}
		if strings.TrimSpace(cookiesFromBrowser) != "" {
			fallbackArgs = append(fallbackArgs, "--cookies-from-browser", cookiesFromBrowser)
		}
		if strings.TrimSpace(cookiesFile) != "" {
			fallbackArgs = append(fallbackArgs, "--cookies", cookiesFile)
		}
		fallbackArgs = append(fallbackArgs, videoURL)
		fallback := exec.Command("yt-dlp", fallbackArgs...)
		var fbOut bytes.Buffer
		var fbErr bytes.Buffer
		fallback.Stdout = &fbOut
		fallback.Stderr = &fbErr
		if fbRunErr := fallback.Run(); fbRunErr != nil {
			return "", fmt.Errorf("yt-dlp failed: %w\n%s", err, stderr.String())
		}
		out = fbOut
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" && fileExists(line) {
			return line, nil
		}
	}
	return "", errors.New("could not determine downloaded video path")
}

func findBestSourceSRT(videoPath string) (string, error) {
	dir := filepath.Dir(videoPath)
	base := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))

	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}

	var srts []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, base) && strings.HasSuffix(strings.ToLower(name), ".srt") {
			srts = append(srts, filepath.Join(dir, name))
		}
	}
	if len(srts) == 0 {
		return "", errors.New("no .srt found")
	}

	sort.Strings(srts)
	for _, s := range srts {
		low := strings.ToLower(filepath.Base(s))
		if strings.Contains(low, ".en") {
			continue
		}
		return s, nil
	}
	return srts[0], nil
}

func transcribe(videoPath, outDir, model string) (string, error) {
	audioPath := strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + ".wav"
	ff := exec.Command("ffmpeg", "-y", "-i", videoPath, "-vn", "-ac", "1", "-ar", "16000", audioPath)
	if out, err := ff.CombinedOutput(); err != nil {
		return "", fmt.Errorf("ffmpeg failed: %w\n%s", err, string(out))
	}

	totalSeconds := probeAudioDurationSeconds(audioPath)
	generated := filepath.Join(outDir, strings.TrimSuffix(filepath.Base(audioPath), filepath.Ext(audioPath))+".srt")

	py := `
import sys
from faster_whisper import WhisperModel

input_audio, model_name, out_srt = sys.argv[1], sys.argv[2], sys.argv[3]

model = WhisperModel(model_name, device="cpu", compute_type="int8")
segments, info = model.transcribe(input_audio)

with open(out_srt, "w", encoding="utf-8") as f:
    idx = 1
    for seg in segments:
        print(f"PROGRESS:{seg.end}", flush=True)

        def ts(t):
            h = int(t // 3600)
            m = int((t % 3600) // 60)
            s = int(t % 60)
            ms = int((t - int(t)) * 1000)
            return f"{h:02d}:{m:02d}:{s:02d},{ms:03d}"

        f.write(f"{idx}\n")
        f.write(f"{ts(seg.start)} --> {ts(seg.end)}\n")
        f.write((seg.text or "").strip() + "\n\n")
        idx += 1
`

	wh := exec.Command("python3", "-c", py, audioPath, model, generated)
	stdout, err := wh.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("failed to capture faster-whisper stdout: %w", err)
	}
	var stderr bytes.Buffer
	wh.Stderr = &stderr

	if err := wh.Start(); err != nil {
		return "", fmt.Errorf("failed to start faster-whisper: %w", err)
	}

	start := time.Now()
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "PROGRESS:") {
			v := strings.TrimPrefix(line, "PROGRESS:")
			processed, _ := strconv.ParseFloat(v, 64)
			elapsed := time.Since(start)
			if totalSeconds > 0 && processed > 0 {
				pct := (processed / totalSeconds) * 100
				if pct > 100 {
					pct = 100
				}
				rate := processed / elapsed.Seconds()
				etaSec := 0.0
				if rate > 0 {
					etaSec = (totalSeconds - processed) / rate
					if etaSec < 0 {
						etaSec = 0
					}
				}
				eta := time.Duration(etaSec * float64(time.Second))
				fmt.Printf("\rTranscribing... %5.1f%% | elapsed %s | eta %s", pct, elapsed.Round(time.Second), eta.Round(time.Second))
			} else {
				fmt.Printf("\rTranscribing... elapsed %s", elapsed.Round(time.Second))
			}
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return "", fmt.Errorf("failed reading faster-whisper output: %w", scanErr)
	}

	err = wh.Wait()
	fmt.Print("\rTranscribing... done                                        \n")
	if err != nil {
		return "", fmt.Errorf("faster-whisper failed: %w\n%s", err, stderr.String())
	}

	if !fileExists(generated) {
		return "", errors.New("faster-whisper completed but srt not found")
	}
	return generated, nil
}

func probeAudioDurationSeconds(audioPath string) float64 {
	cmd := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", audioPath)
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func translateSRTWithPython(sourceSRT, destSRT, sourceLang, targetLang string) error {
	py := `
import sys
from deep_translator import GoogleTranslator

src, dst, src_lang, tgt = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
translator = GoogleTranslator(source=src_lang, target=tgt)

with open(src, 'r', encoding='utf-8') as f:
    lines = f.read().splitlines()

out = []
for line in lines:
    s = line.strip()
    if (not s) or s.isdigit() or ('-->' in s):
        out.append(line)
        continue
    try:
        translated = translator.translate(line)
        out.append(translated if translated is not None else line)
    except Exception:
        out.append(line)

with open(dst, 'w', encoding='utf-8') as f:
    f.write('\n'.join(out) + '\n')
`
	cmd := exec.Command("python3", "-c", py, sourceSRT, destSRT, sourceLang, targetLang)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("deep-translator step failed: %w\n%s", err, string(out))
	}
	return nil
}

type languageOption struct {
	Code string
	Name string
}

var languageOptions = []languageOption{
	{Code: "auto", Name: "Auto detect"},
	{Code: "en", Name: "English"},
	{Code: "id", Name: "Indonesian"},
	{Code: "ms", Name: "Malay"},
	{Code: "ja", Name: "Japanese"},
	{Code: "ko", Name: "Korean"},
	{Code: "zh-CN", Name: "Chinese (Simplified)"},
	{Code: "zh-TW", Name: "Chinese (Traditional)"},
	{Code: "es", Name: "Spanish"},
	{Code: "fr", Name: "French"},
	{Code: "de", Name: "German"},
}

func pickLanguage(title, defaultCode string) string {
	fmt.Println(title + ":")
	for i, l := range languageOptions {
		fmt.Printf("  %d) %s (%s)\n", i+1, l.Name, l.Code)
	}
	fmt.Printf("  0) Custom language code\n")
	fmt.Printf("Enter choice (default %s): ", defaultCode)

	reader := bufio.NewReader(os.Stdin)
	input, _ := reader.ReadString('\n')
	input = strings.TrimSpace(input)
	if input == "" {
		return defaultCode
	}

	idx, err := strconv.Atoi(input)
	if err == nil {
		if idx == 0 {
			fmt.Print("Enter custom language code: ")
			c, _ := reader.ReadString('\n')
			c = strings.TrimSpace(c)
			if c != "" {
				return c
			}
			return defaultCode
		}
		if idx > 0 && idx <= len(languageOptions) {
			return languageOptions[idx-1].Code
		}
	}

	return input
}

func extractYouTubeID(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if strings.Contains(u.Host, "youtu.be") {
		id := strings.Trim(strings.TrimSpace(u.Path), "/")
		if id != "" {
			return id
		}
	}
	qID := strings.TrimSpace(u.Query().Get("v"))
	if qID != "" {
		return qID
	}
	return ""
}

func findExistingVideoByID(outDir, id string) string {
	var found string
	_ = filepath.WalkDir(outDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		name := strings.ToLower(d.Name())
		if strings.Contains(name, "["+strings.ToLower(id)+"]") {
			ext := strings.ToLower(filepath.Ext(name))
			switch ext {
			case ".mp4", ".mkv", ".webm", ".mov", ".m4v":
				found = path
				return filepath.SkipDir
			}
		}
		return nil
	})
	return found
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
