# Livia — family photo & video server

A self-hosted gallery for Livia's photos and videos. It is a single Go binary that uses only the standard library and has no database.

## What it does

- **Large storage.** Uploads stream straight to disk. A 2 GB video upload peaked at about 18 MB of server RAM in testing. Capacity is whatever the mounted volume holds, and the header shows free space.
- **Automatic categories.**
  - *Kind:* photo or video, detected from the file content.
  - *When:* the capture date, taken from EXIF `DateTimeOriginal` when present. Otherwise it falls back to the file's last-modified date, then to the upload time.
  - *Age:* Livia's age at capture ("1y 2m" / "1岁2个月"), shown when `BIRTHDATE` is set.
  - *Category:* a free-text label such as Birthday or Summer house. You set it at upload and can change it later.
- **Gallery views.** Group by age or by month, and filter by photo, video or category. Includes a lightbox, download and delete.
- **Bilingual UI.** English and 简体中文. The language is detected automatically and can be toggled.
- **Duplicate detection.** Re-uploading the same file (same SHA-256) is a no-op.
- **Video seeking.** HTTP range requests let you seek without downloading the whole file.
- **Privacy.** HTTP Basic Auth, `noindex`, and no third-party requests.

## Viewable from mainland China

The app side is handled:

- **No external requests at all.** It uses no Google Fonts, CDNs, analytics, reCAPTCHA or embeds; those are blocked or very slow in China and would make the page hang. A strict `Content-Security-Policy: default-src 'self'` enforces this.
- **System CJK fonts.** The page uses PingFang SC, Microsoft YaHei and Noto Sans CJK, so it downloads no font files.
- **Small thumbnails.** The grid loads server-made thumbnails of about 40 KB each, not 5 MB originals. Videos are fetched only when someone opens them.

**Hosting is the part that decides reachability.** Recommendations:

1. **Host outside mainland China, but close to it.** Hong Kong, Singapore or Tokyo regions work well. Alibaba Cloud International and Tencent Cloud Hong Kong are common choices, and most major clouds have a Hong Kong region. A Stockholm-only server also works, but expect slow video loading for relatives in China.
2. **Don't host in mainland China** unless you want to go through ICP 备案 (government website registration), which mainland hosting requires.
3. **Don't front it with Cloudflare's free plan.** It is often slow or flaky from China. Plain HTTPS on your own domain via Caddy (included) is the simpler choice.
4. **Use a neutral domain.** A `.com` or `.se` domain is fine.
5. **Test reachability from China** with an online "ping/HTTP test from China" checker (e.g. Chinaz or 17CE). Better still, ask a relative to open the site before you rely on it.

## Run locally

```bash
DATA_DIR=./data BIRTHDATE=2024-03-20 AUTH_USER=family AUTH_PASS=change-me go run .
# open http://localhost:8080
```

## Deploy (Docker + Caddy, automatic HTTPS)

**Step-by-step guide for Tencent Cloud Lighthouse (Hong Kong): [DEPLOY.md](DEPLOY.md).**

On any Ubuntu server, a single command installs Docker, writes `.env`, and starts the app behind Caddy:

```bash
sudo ./scripts/setup-lighthouse.sh --domain livia.example.com --birthdate 2024-03-20
```

`docker-compose.yml` reads `DOMAIN`, `BIRTHDATE`, `LIVIA_PASS` and `LIVIA_DATA` (the host path for media) from `.env`.

App environment variables:

| Env | Default | Meaning |
|---|---|---|
| `DATA_DIR` | `./data` | Where media, thumbnails and the index live |
| `ADDR` | `:8080` | Listen address |
| `CHILD_NAME` | `Livia` | Shown in the header |
| `BIRTHDATE` | — | `YYYY-MM-DD`; enables age categories |
| `AUTH_USER` / `AUTH_PASS` | — | Basic Auth (strongly recommended) |
| `MAX_UPLOAD_GB` | `20` | Per-file limit |

## Storage layout

```
data/
  index.jsonl          one JSON line per item (append-only; compacted on edit/delete)
  media/YYYY/MM/<id>.<ext>
  thumbs/<id>.jpg
```

To back up, copy the whole `data/` directory (e.g. `restic` or `rclone` to object storage). Everything needed to rebuild the gallery is in it.

## API

| Method | Path | |
|---|---|---|
| `GET` | `/api/items?kind=photo\|video&category=…` | List items, newest first |
| `GET` | `/api/stats` | Disk space, counts per category and kind |
| `POST` | `/api/upload` | Multipart upload with fields `category` and `takenAt` (epoch ms), then `file`; one file per request |
| `PATCH` | `/api/items/{id}` | Body `{"category": "…"}` |
| `DELETE` | `/api/items/{id}` | Delete an item |
| `GET` | `/media/{id}` | Original file (range-capable); add `?download=1` to download |
| `GET` | `/thumb/{id}` | Thumbnail |

## Known gaps / next steps

- **Video posters and lighter playback copies.** These need `ffmpeg` in the image. Low-bitrate 720p copies would help a lot on slow cross-border links.
- **HEIC (iPhone) photos.** They are stored and downloadable, but browsers other than Safari can't preview them and the server can't make thumbnails without `libheif`. Setting iPhones to "Most Compatible" (JPEG) avoids this.
- **Single shared login.** Per-relative accounts or expiring share links could come next.
- **No resumable uploads.** A dropped connection restarts that file. A chunked upload protocol (e.g. tus) would fix this for very large videos on flaky networks.
