# Deploying on Tencent Cloud Lighthouse (Hong Kong)

Start on the smallest bundle and grow only when you need to.

## What you pay

| Item | Spec | Price |
|---|---|---|
| Lighthouse Starter bundle, Hong Kong | 2 vCPU · 2 GB RAM · 40 GB SSD · 20 Mbps · 512 GB traffic/month | **$6/month** |
| Extra traffic (only if you exceed 512 GB) | | $0.12/GB, billed hourly |
| Cloud disk (later, when 40 GB is full) | High-Performance | $0.05/GB/month |

Lighthouse bundles and disks are **monthly/yearly prepaid only**; there is no hourly billing. To keep it flexible:
- Buy **1 month** and turn **auto-renew on**. Stop renewing whenever you like.
- An expired instance can be renewed within 15 days. After that, its data is erased.

The 40 GB system disk leaves roughly 30 GB for media. That's enough to start; add a cloud disk when it fills (see [Growing storage](#growing-storage)).

## 1. Prerequisites

- **A Tencent Cloud International account** at tencentcloud.com, with identity verified and a payment method added.
- **A domain name** from any registrar. HTTPS needs one.
- **An SSH key on your laptop.** Check for `~/.ssh/id_ed25519.pub`; if it isn't there, run `ssh-keygen -t ed25519`.

## 2. Create the instance (console)

In the **Lighthouse console**, click **Create**:

1. **Region:** China (Hong Kong). It can't be changed later.
2. **Image:** *OS image* → **Ubuntu 24.04 LTS**, or 22.04.
3. **Bundle:** the cheapest **Starter** bundle (2 vCPU / 2 GB / 40 GB / 20 Mbps).
4. **Login:** choose an **SSH key pair** and import your `id_ed25519.pub`.
5. **Duration:** **1 month**, with **auto-renewal** ticked.

Then open the instance → **Firewall** tab and make sure these rules exist:
- **TCP 22** (SSH)
- **TCP 80** (needed for certificate issuance)
- **TCP 443** (HTTPS)
- **UDP 443** (optional, for HTTP/3)

## 3. Point your domain at it (optional at first)

**No domain yet?** Skip this step and pass the server's public IP as `--domain`, e.g. `--domain 124.156.152.186`. Let's Encrypt issues free certificates for bare IPs. They're short-lived (about 6 days), and Caddy renews them automatically. You get a real padlock on `https://<IP>` with no browser warning.

When you get a domain later, point its A record at the IP and re-run the script with `--domain livia.yourdomain.com`.

**With a domain:**

At your DNS provider, create an **A record** (e.g. `livia.yourdomain.com`) pointing to the instance's **public IP**.

## 4. Install

```bash
ssh ubuntu@<PUBLIC_IP>

# Public repo:
git clone https://github.com/hantao-wang-telnesstech/livia-site.git && cd livia-site
# Private repo? Copy it from your laptop instead:
#   rsync -a --exclude .git --exclude data ./livia-site/ ubuntu@<PUBLIC_IP>:livia-site/

sudo ./scripts/setup-lighthouse.sh --domain livia.yourdomain.com --birthdate 2024-03-20
```

The script:
- Installs Docker.
- Adds 2 GB of swap.
- Creates `/srv/livia` for the media.
- Generates a password into `.env`.
- Builds the app and starts it behind Caddy, which issues the HTTPS certificate automatically.

At the end it prints the URL and login. It also warns you if DNS doesn't point at the server yet. That's normal right after creating the record; Caddy retries until it does.

## 5. Check it from China

Ask a relative to open the site and play a video. You can also use a "website speed test from China" tool (e.g. Chinaz or 17CE). If one carrier, typically China Mobile, is slow, see the alternatives in the README.

## Day-to-day

```bash
cd ~/livia-site
git pull && sudo docker compose up -d --build   # deploy a new version
sudo docker compose logs -f livia               # follow logs
cat .env                                        # see the password
df -h /srv/livia                                # free space
```

To change the password, edit `LIVIA_PASS` in `.env`, then run `sudo docker compose up -d`.

## Growing storage

When the system disk is getting full:

1. In the Lighthouse console, go to **Cloud Disk** → **Create**. Choose the **same region and availability zone** as the instance and pick a size, e.g. 200 GB.
2. Attach the disk to the instance.
3. On the server, run:

```bash
lsblk                                   # find the new empty disk, usually /dev/vdb
sudo ./scripts/setup-lighthouse.sh --data-disk /dev/vdb
```

The script:
- Formats the disk, but only if it's empty.
- Mounts it at `/mnt/storage` and adds it to `/etc/fstab`.
- Copies the existing media across.
- Restarts the app on the new disk.

It leaves the old copy in `/srv/livia` until you delete it. Disks can be expanded later in the console. After expanding, run `sudo resize2fs /dev/vdb`.

To get more CPU, RAM or bandwidth, use **Upgrade** on the instance. Bundles can only be upgraded, not downgraded.

## Backups

Family photos are irreplaceable, so keep a second copy of the media folder somewhere else. A periodic `rsync` of `/srv/livia`, or `/mnt/storage/livia`, to your laptop or a NAS is the simplest option. Lighthouse snapshots protect against mistakes on the server, but not against losing the account.
