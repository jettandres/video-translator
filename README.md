# video-translator (PoC)

CLI PoC for:
1. Download YouTube video via `yt-dlp`
2. Download subtitles if available
3. If no subtitles, extract audio + transcribe with `faster-whisper` (CPU)
4. Translate subtitle to English (or any target) via `deep-translator`

## Requirements

- Go 1.22+
- `yt-dlp`
- `ffmpeg`
- Python 3
- `faster-whisper`
- `deep-translator`

Create and activate venv (fish shell):

```fish
python3 -m venv .venv
source .venv/bin/activate.fish
python -m pip install -U pip setuptools wheel
pip install faster-whisper deep-translator
```

If you're on bash/zsh:

```bash
python3 -m venv .venv
source .venv/bin/activate
python -m pip install -U pip setuptools wheel
pip install faster-whisper deep-translator
```

## Build

```bash
go build -o video-translator .
```

## Run

```bash
./video-translator -url "https://www.youtube.com/watch?v=VIDEO_ID" -to en -out output

# if YouTube blocks with bot-check, pass auth cookies:
./video-translator -url "https://www.youtube.com/watch?v=VIDEO_ID" -to en -out output -cookies-from-browser firefox
```

Optional:

```bash
./video-translator -url "..." -to en -out output -whisper-model small
./video-translator -url "..." -to en -out output -cookies-file /path/to/cookies.txt
./video-translator -url "..." -to en -out output -sub-langs "en.*,en"
```

## Output

Inside `output/` you should get per-video folders, e.g.:

- `output/My Random Video [VIDEO_ID]/My Random Video [VIDEO_ID].webm`
- `output/My Random Video [VIDEO_ID]/subtitles/*.en.srt`

If YouTube subtitles exist, source `.srt` may be next to the video file.
If generated via faster-whisper, source `.srt` is created in `subtitles/`.

## Notes

- This is a personal-use PoC.
- Translation is line-based and simple; long lines may be imperfect.
- If YouTube already has English subtitles, this PoC may still generate `.en.srt` from detected source subtitle.
