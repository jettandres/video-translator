package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	url := flag.String("url", "", "YouTube URL")
	to := flag.String("to", "en", "Target subtitle language")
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
	if err := translateSRTWithPython(sourceSRT, enSRT, *to); err != nil {
		fatal(err)
	}
	fmt.Println("Translated subtitle:", enSRT)
}

func downloadWithSubs(url, outDir, cookiesFromBrowser, cookiesFile, subLangs string) (string, error) {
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
	args = append(args, url)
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
		fallbackArgs = append(fallbackArgs, url)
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
	if out, err := wh.CombinedOutput(); err != nil {
		return "", fmt.Errorf("faster-whisper failed: %w\n%s", err, string(out))
	}

	if !fileExists(generated) {
		return "", errors.New("faster-whisper completed but srt not found")
	}
	return generated, nil
}

func translateSRTWithPython(sourceSRT, destSRT, targetLang string) error {
	py := `
import sys
from deep_translator import GoogleTranslator

src, dst, tgt = sys.argv[1], sys.argv[2], sys.argv[3]
translator = GoogleTranslator(source='auto', target=tgt)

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
	cmd := exec.Command("python3", "-c", py, sourceSRT, destSRT, targetLang)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("deep-translator step failed: %w\n%s", err, string(out))
	}
	return nil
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
