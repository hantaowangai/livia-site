#!/usr/bin/env bash
# One-shot setup for a fresh Tencent Cloud Lighthouse (Ubuntu 22.04/24.04) instance.
# Safe to re-run: it only changes what is missing.
#
# First install (system disk only — fine to start with):
#   sudo ./scripts/setup-lighthouse.sh --domain livia.example.com --birthdate 2024-03-20
# No domain yet? Use the public IP (gets a short-lived Let's Encrypt IP certificate):
#   sudo ./scripts/setup-lighthouse.sh --domain 124.156.152.186 --birthdate 2024-03-20
#
# Later, after attaching a cloud disk in the Lighthouse console (moves existing media onto it):
#   sudo ./scripts/setup-lighthouse.sh --data-disk /dev/vdb
set -euo pipefail

DOMAIN="" BIRTHDATE="" DATA_DISK=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --domain)    DOMAIN="$2"; shift 2 ;;
    --birthdate) BIRTHDATE="$2"; shift 2 ;;
    --data-disk) DATA_DISK="$2"; shift 2 ;;
    -h|--help)   sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 1 ;;
  esac
done

[[ $EUID -eq 0 ]] || { echo "run with sudo" >&2; exit 1; }
REPO_DIR="$(cd "$(dirname "$0")/.." && pwd)"
ENV_FILE="$REPO_DIR/.env"
cd "$REPO_DIR"
log() { printf '\n\033[1;33m==> %s\033[0m\n' "$*"; }

# Read existing .env values so re-runs keep them.
getenv() { [[ -f "$ENV_FILE" ]] && grep -E "^$1=" "$ENV_FILE" | tail -1 | cut -d= -f2- || true; }
setenv() {
  touch "$ENV_FILE"; chmod 600 "$ENV_FILE"
  if grep -qE "^$1=" "$ENV_FILE"; then sed -i "s|^$1=.*|$1=$2|" "$ENV_FILE"; else echo "$1=$2" >> "$ENV_FILE"; fi
}

DOMAIN="${DOMAIN:-$(getenv DOMAIN)}"
BIRTHDATE="${BIRTHDATE:-$(getenv BIRTHDATE)}"
[[ -n "$DOMAIN" ]] || { echo "--domain is required on first run" >&2; exit 1; }
if [[ -n "$BIRTHDATE" && ! "$BIRTHDATE" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
  echo "--birthdate must be YYYY-MM-DD" >&2; exit 1
fi
# Let's Encrypt issues bare-IP certificates only under the short-lived (~6 day) profile.
if [[ "$DOMAIN" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then ACME_PROFILE=shortlived; IS_IP=1
else ACME_PROFILE=classic; IS_IP=0; fi

# ---------- Docker ----------
if ! command -v docker >/dev/null; then
  log "Installing Docker"
  apt-get update -q
  apt-get install -yq ca-certificates curl
  curl -fsSL https://get.docker.com | sh
fi
systemctl enable --now docker >/dev/null
command -v rsync >/dev/null || apt-get install -yq rsync

# ---------- swap (smallest bundle has 2 GB RAM; image build needs headroom) ----------
if ! swapon --show | grep -q .; then
  log "Adding 2 GB swap"
  fallocate -l 2G /swapfile && chmod 600 /swapfile && mkswap /swapfile >/dev/null && swapon /swapfile
  grep -q '^/swapfile' /etc/fstab || echo '/swapfile none swap sw 0 0' >> /etc/fstab
fi

# ---------- storage ----------
OLD_DATA="$(getenv LIVIA_DATA)"
if [[ -n "$DATA_DISK" ]]; then
  [[ -b "$DATA_DISK" ]] || { echo "$DATA_DISK is not a block device (check 'lsblk')" >&2; exit 1; }
  if findmnt -rn -S "$DATA_DISK" >/dev/null; then
    MNT="$(findmnt -rn -S "$DATA_DISK" -o TARGET | head -1)"
  else
    MNT=/mnt/storage
    if [[ -z "$(blkid -o value -s TYPE "$DATA_DISK" || true)" ]]; then
      if lsblk -rn -o NAME "$DATA_DISK" | tail -n +2 | grep -q .; then
        echo "$DATA_DISK has partitions but no filesystem on the device itself — refusing to touch it" >&2; exit 1
      fi
      log "Formatting empty disk $DATA_DISK as ext4"
      mkfs.ext4 -q -L livia-data "$DATA_DISK"
    fi
    UUID="$(blkid -o value -s UUID "$DATA_DISK")"
    mkdir -p "$MNT"
    grep -q "$UUID" /etc/fstab || echo "UUID=$UUID $MNT ext4 defaults,nofail 0 2" >> /etc/fstab
    mount "$MNT"
  fi
  NEW_DATA="$MNT/livia"
else
  NEW_DATA="${OLD_DATA:-/srv/livia}"
fi
mkdir -p "$NEW_DATA"

if [[ -n "$OLD_DATA" && "$OLD_DATA" != "$NEW_DATA" && -d "$OLD_DATA" ]]; then
  log "Moving media from $OLD_DATA to $NEW_DATA"
  docker compose stop livia 2>/dev/null || true
  rsync -a "$OLD_DATA"/ "$NEW_DATA"/
  echo "Copied. The old copy is left at $OLD_DATA — delete it once the site looks right."
fi
chown -R 10001:10001 "$NEW_DATA"   # the container runs as uid 10001

# ---------- config ----------
setenv DOMAIN "$DOMAIN"
setenv ACME_PROFILE "$ACME_PROFILE"
setenv LIVIA_DATA "$NEW_DATA"
[[ -n "$BIRTHDATE" ]] && setenv BIRTHDATE "$BIRTHDATE"
if [[ -z "$(getenv LIVIA_PASS)" ]]; then
  setenv LIVIA_PASS "$(openssl rand -base64 18 | tr -d '/+=' | cut -c1-20)"
fi

# ---------- run ----------
log "Building and starting"
docker compose up -d --build
docker image prune -f >/dev/null

PUBLIC_IP="$(curl -fsS --max-time 5 https://api.ipify.org || hostname -I | awk '{print $1}')"
DNS_IP="$(getent ahostsv4 "$DOMAIN" | awk 'NR==1{print $1}' || true)"
log "Done"
echo "  Site:      https://$DOMAIN"
LOGIN_USER="$(getenv LIVIA_USER)"
echo "  Login:     ${LOGIN_USER:-family} / $(getenv LIVIA_PASS)"
echo "  Media in:  $NEW_DATA  ($(df -h --output=avail "$NEW_DATA" | tail -1 | tr -d ' ') free)"
if [[ $IS_IP -eq 1 ]]; then
  [[ "$DOMAIN" == "$PUBLIC_IP" ]] || echo "  ⚠ --domain $DOMAIN is not this server's public IP ($PUBLIC_IP) — the certificate will fail."
  echo
  echo "  Using a short-lived IP certificate (renewed automatically every few days)."
  echo "  When you have a domain: point its A record here, then re-run with --domain <your.domain>."
elif [[ "$DNS_IP" != "$PUBLIC_IP" ]]; then
  echo
  echo "  ⚠ $DOMAIN resolves to '${DNS_IP:-nothing}', but this server is $PUBLIC_IP."
  echo "    Point an A record at $PUBLIC_IP; Caddy will get the HTTPS certificate automatically once it does."
fi
echo
echo "  The first certificate takes ~30 s. If the site doesn't load: sudo docker compose logs caddy"
