# Deploying Vera v2: the full walkthrough

This takes you from nothing to Vera running on the internet: the API and worker, the web, and mobile builds on testers' phones. It's written to be followed top to bottom, one platform at a time. Do it all for **staging** first; [Part 14](#part-14--production) turns the same server into **production**.

Menu names are as they were in late 2026. Dashboards move things around: if a menu isn't where the guide says, look for the thing described (for example "API keys") in the dashboard's search or settings.

## What it costs

| | Staging | Production, launch to a few thousand users |
| --- | --- | --- |
| Server (API, worker, Redis, web, admin) | OVHcloud VPS-1: **about €6.49/month** before tax, flat | The same server: nothing extra |
| Postgres | Supabase Free: **$0** | Supabase Pro: **$25/month**, flat with its spend cap on |
| Email, payments, pictures, push, builds | Free tiers | Free tiers, each capped ([Part 16](#part-16--keeping-the-bill-flat)) |
| Vera's assistant | Prepaid Anthropic credit you choose | Prepaid credit, with a monthly limit |
| **Total** | **≈ €6.49/month** + any assistant credit | **≈ $33/month** + assistant credit |

**Don't pay before you need to.** Stay on the staging column while only testers use Vera. Move to the production column just before real tickets go on sale: from then on the database holds other people's money and tickets, and Supabase Free keeps no backups.

Plus your domain (yearly), Apple's developer program ($99/year, for iPhones) and Google Play ($25 once).

**How it fits together:** one small server runs everything that is ours (the API, the background worker, Redis and the Next.js web) behind Caddy, which gets free HTTPS certificates. Postgres lives on Supabase. Vera hasn't launched, so v2 starts on an empty database: nothing is copied from v1's MongoDB.

## The order

| Part | Platform | What you'll leave with |
| --- | --- | --- |
| 1 | Your computer | The tools and an SSH key |
| 2 | Your domain's DNS | Addresses you can point at the server |
| 3 | Supabase | The database connection string |
| 4 | OVHcloud | The server and its IP address |
| 5 | DNS again | `api-staging` and `staging` pointing at the server |
| 6 | The server | Docker installed, the code cloned |
| 7 | Resend | An email API key and a verified domain |
| 8 | Paystack | Test secret key |
| 9 | Cloudinary | Cloud name, API key and secret |
| 10 | Anthropic | An API key with a spending ceiling |
| 11 | Your computer | The three signing keys |
| 12 | The server | Vera running on HTTPS |
| 13 | Expo, Apple, Google | App builds on testers' phones |
| 14 | The same server + Supabase Pro | Production |
| 15 | The server | Releasing new versions |
| 16 | Every platform | Caps that keep the bill flat |
| 17 | v1 | Switched off safely |

Keep a note open (in your password manager is best) and paste every key, password and address into it as you go. You'll need most of them in Part 12.

---

## Part 1 — Your computer

You need:

- **Git** and **Go** (you already use both for this repo).
- **Node.js 20+** and the Expo CLI for builds: `npm install -g eas-cli`.
- **An SSH key** to log in to servers. Check for one:
  ```bash
  ls ~/.ssh/id_ed25519.pub
  ```
  If it's missing, create one (press Enter to accept the location, and set a passphrase):
  ```bash
  ssh-keygen -t ed25519 -C "vera-servers"
  ```
  Print the public half; you'll put it on the server in Part 6:
  ```bash
  cat ~/.ssh/id_ed25519.pub
  ```
  Only ever share the `.pub` file.

---

## Part 2 — Your domain's DNS

You need a domain (the guide uses `vera.app`; use yours). Log in wherever its DNS is managed: your registrar (Namecheap, GoDaddy, Qservers, WhoGoHost…) or Cloudflare if you moved it there.

Find the **DNS records** page (often "DNS", "Manage DNS", "Advanced DNS" or "Zone editor"). You'll add records in [Part 5](#part-5--point-the-addresses-at-the-server) and [Part 7](#part-7--resend-email). Leave the tab open.

> **If your DNS is on Cloudflare:** records you add for the server must be **DNS only** (grey cloud), not proxied (orange cloud), so Caddy can get its certificates directly.

---

## Part 3 — Supabase (the database)

Supabase charges per **organization**: upgrading an organization to Pro covers one project, and each extra project in it costs more. So staging goes in its own free organization, and production later in a paid one.

### 3.1 Create the staging organization and project

1. Go to **supabase.com** → **Start your project** and sign up (GitHub sign-in is fine).
2. When asked for an organization, name it **Vera Staging**, type **Personal**, plan **Free**.
3. Click **New project**:
   - **Name:** `vera-staging`
   - **Database password:** click **Generate a password**, then copy it into your note. You can't see it again (you can reset it).
   - **Region:** **Central EU (Frankfurt)**, `eu-central-1`.
   - Leave the rest as is and click **Create new project**. It takes about two minutes.

### 3.2 Turn off the Data API

Supabase normally lets apps read your tables directly with a public key. v2 keeps its tables to itself without the row-level rules that would make that safe, so it must be off.

1. In the project, open **Project Settings** (gear icon, bottom left) → **Data API**.
2. Turn off **Enable Data API**, or, if your dashboard shows **Exposed schemas** instead, remove `public` (and leave the list empty).
3. Save.

### 3.3 Enable the three extensions

1. **Database** (left menu) → **Extensions**.
2. Search for each and switch it on, accepting the suggested schema: **postgis**, **pg_trgm**, **citext**.

### 3.4 Copy the connection string

1. Click **Connect** at the top of the project.
2. Choose the **Session pooler** tab (not "Direct connection", not "Transaction pooler").
   - Why: v2 holds a listening connection open for live updates and its job queue. The transaction pooler (port **6543**) breaks that. The session pooler (port **5432**) works and reaches the database over normal IPv4.
3. Copy the URI. It looks like:
   ```text
   postgres://postgres.abcdefghijkl:[YOUR-PASSWORD]@aws-0-eu-central-1.pooler.supabase.com:5432/postgres
   ```
4. Replace `[YOUR-PASSWORD]` with the password from 3.1 and add `?sslmode=require` to the end. Save it in your note as **staging DATABASE_URL**.

The free plan pauses a project after a week without activity. If staging sits unused, open the project and click **Restore** to wake it.

---

## Part 4 — OVHcloud (the server)

One **VPS-1** (4 CPUs, 8 GB of memory, 75 GB disk) runs everything. Nothing in Vera depends on OVHcloud: if it turns down your card, any plain Ubuntu 24.04 server with 4 GB of memory or more works the same way (Contabo's VPS 10 is the next cheapest; check its one-time setup fee).

1. Go to **ovhcloud.com** → **VPS** and choose **VPS-1**.
2. **Location:** Germany if it's offered, otherwise France. Close to the Frankfurt database keeps Vera quick.
3. **Operating system:** plain **Ubuntu 24.04**, with no control panel or ready-made app.
4. **Billing:** monthly with no commitment, so you can leave at any time.
5. Leave paid extras off (extra backups, snapshots, more disk). The server holds nothing you can't rebuild: the data is in Supabase and the code is on GitHub.
6. If the form offers an **SSH key**, paste the line from Part 1. Otherwise you'll add it in Part 6.
7. Check the total **and the renewal price**, then pay.

When it's ready, copy its **IPv4 address** into your note as **server IP**. OVHcloud also gives you a username (`ubuntu`) and, if you didn't add an SSH key, a temporary password. If you can't find them, open the VPS in the **OVHcloud Control Panel**.

---

## Part 5 — Point the addresses at the server

Back in your DNS records (Part 2), add two **A** records pointing at the **server IP**:

| Type | Name / Host | Value | TTL |
| --- | --- | --- | --- |
| A | `api-staging` | server IP | Auto / 300 |
| A | `staging` | server IP | Auto / 300 |
| A | `admin-staging` | server IP | Auto / 300 (only if you'll run [the admin](#the-admin)) |

(Some providers want the full name, `api-staging.vera.app`; others just the part before your domain.)

Check from your computer after a few minutes; both should print the server's IP:

```bash
dig +short api-staging.vera.app
dig +short staging.vera.app
```

---

## Part 6 — Prepare the server

### 6.1 Log in

```bash
ssh ubuntu@<server IP>
```

Type `yes` the first time. If it asks for a password, use the temporary one. The server may make you choose a new one and then close the connection: log in again with the new one.

If you had to use a password, add your SSH key now. **On your computer:**

```bash
ssh-copy-id -i ~/.ssh/id_ed25519.pub ubuntu@<server IP>
```

Then make sure the key works by itself. This must log you in **without** asking for the server's password (your key's own passphrase is fine):

```bash
ssh -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no ubuntu@<server IP>
```

Only once that works, turn password logins off, since bots guess passwords all day. On the server:

```bash
printf 'PasswordAuthentication no\nKbdInteractiveAuthentication no\n' | sudo tee /etc/ssh/sshd_config.d/01-vera.conf
sudo sshd -t && sudo systemctl restart ssh
```

Keep that window open and check you can still log in from a second one before you close it.

### 6.2 Update it and install Docker

```bash
sudo apt update && sudo apt -y upgrade
curl -fsSL https://get.docker.com | sudo sh
sudo usermod -aG docker $USER
exit
```

Log back in (`ssh ubuntu@<IP>`) so the Docker permission takes effect, then check:

```bash
docker run --rm hello-world
```

Add 4 GB of swap, in case building a new version while Vera runs needs more memory than the server has. Without it, a build could be killed or take Vera down with it.

```bash
sudo fallocate -l 4G /swapfile && sudo chmod 600 /swapfile
sudo mkswap /swapfile && sudo swapon /swapfile
echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab
```

### 6.3 The firewall

Allow only SSH and web traffic. The order matters: allow SSH **before** turning the firewall on, or you'll lock yourself out.

```bash
sudo ufw allow OpenSSH
sudo ufw allow 80/tcp
sudo ufw allow 443
sudo ufw enable
sudo ufw status
```

Docker opens the ports it publishes by itself, whatever this firewall says. Here that's only Caddy's 80 and 443: Redis, the API and the worker are never published, so keep it that way if you edit `compose.yaml`.

### 6.4 Give the server read access to the code

The repos are private on GitHub, so the server needs its own read-only key for each one. GitHub only allows a deploy key on one repo, so make two.

On the server:

```bash
ssh-keygen -t ed25519 -f ~/.ssh/vera_backend -N "" -C "server-backend"
ssh-keygen -t ed25519 -f ~/.ssh/vera_web -N "" -C "server-web"
cat ~/.ssh/vera_backend.pub
```

On GitHub, open the **backend** repo → **Settings** → **Deploy keys** → **Add deploy key**:
- **Title:** `vera server`
- **Key:** paste the output of `cat ~/.ssh/vera_backend.pub`
- Leave **Allow write access** unticked → **Add key**.

Repeat for the **web** repo with `cat ~/.ssh/vera_web.pub`.

Tell SSH which key belongs to which repo:

```bash
cat >> ~/.ssh/config <<'EOF'
Host github-backend
  HostName github.com
  User git
  IdentityFile ~/.ssh/vera_backend
Host github-web
  HostName github.com
  User git
  IdentityFile ~/.ssh/vera_web
EOF
chmod 600 ~/.ssh/config
```

### 6.5 Clone the code

Replace `<owner>` with the GitHub account or organization that owns the repos:

```bash
cd ~
git clone -b v2 git@github-backend:<owner>/backend.git backend-v2
git clone -b web-v2 git@github-web:<owner>/web.git web
ls    # backend-v2  web
```

---

## Part 7 — Resend (email)

Resend sends sign-in codes and receipts. Free: 100 emails a day, 3,000 a month.

### 7.1 Verify your domain

1. Sign up at **resend.com**.
2. **Domains** → **Add domain** → enter your domain (`vera.app`) → region **EU (Ireland)** if offered → **Add**.
3. Resend shows several DNS records (an MX and a TXT for sending, and a TXT for DKIM, usually on a `send` subdomain and `resend._domainkey`). In your DNS records page (Part 2), add **each one exactly as shown**: type, name and value.
4. Back in Resend, click **Verify DNS records**. It can take from minutes to a few hours; wait for **Verified**.

### 7.2 Create an API key

1. **API Keys** → **Create API key**.
2. **Name:** `vera-staging`, **Permission:** **Sending access**, **Domain:** your domain.
3. **Add** and copy the key (starts `re_`) into your note as **staging RESEND_API_KEY**. It's shown once.

Your sender will be something like `Vera <hello@vera.app>`; note that as **EMAIL_FROM**.

---

## Part 8 — Paystack (payments)

### 8.1 Account

1. Sign up at **paystack.com** for a Nigerian business account.
2. You start in **Test Mode** (toggle top right). Test mode works straight away. **Live** mode needs your business verified (documents in **Settings → Compliance** / **Activate business**): start that now, it takes days.

### 8.2 Test keys

1. **Settings** → **API Keys & Webhooks**, in **Test Mode**.
2. Copy the **Test Secret Key** (starts `sk_test_`) into your note as **staging PAYSTACK_SECRET_KEY**. v2 refuses a live key outside production.
3. Leave this page open: you'll add the webhook in Part 12.

You don't need the public key: v2 starts every payment on the server.

---

## Part 9 — Cloudinary (pictures)

1. Sign up at **cloudinary.com** (free plan).
2. Open the **Dashboard** (or **Settings → API Keys**). Copy into your note:
   - **Cloud name**
   - **API Key**
   - **API Secret** (click the eye icon to reveal it)
3. Nothing else to set up: no upload presets. The app uploads straight to Cloudinary with a permission v2 signs, and the secret never leaves the server.

Staging and production can share this account at first; they share its 25 free credits a month.

---

## Part 10 — Anthropic (Vera's assistant)

The assistant is the only service with no free tier. Prepaid credit makes it impossible to overspend.

1. Sign up at **console.anthropic.com**.
2. **Settings** → **Billing** → **Buy credits**: add a small amount (for example $5). Leave **auto-reload off**: when credit runs out, the assistant pauses instead of charging more.
3. **Settings** → **Limits**: set a **monthly spend limit** (for example $5 on staging).
4. **API keys** → **Create key** → name `vera-staging` → copy (starts `sk-ant-`) into your note as **staging ANTHROPIC_API_KEY**.

v2 is set to use the small **Haiku** model and 5 questions per person a day (`backend.env`).

---

## Part 11 — The signing keys (on your computer)

v2 needs three secret keys per environment. Generate them in your own copy of the backend:

```bash
cd backend-v2
go run ./cmd/keygen
```

It prints three lines (`ACCESS_TOKEN_PRIVATE_KEY=…`, `TICKET_SIGNING_PRIVATE_KEY=…`, `FIELD_ENCRYPTION_KEY=…`). Copy them into your note as **staging keys**. Run it again later for production: never share keys between environments.

---

## Part 12 — Start Vera (on the server)

### 12.1 Settings

```bash
ssh ubuntu@<server IP>
cd ~/backend-v2/deploy
cp .env.example .env
cp backend.env.example backend.env
chmod 600 backend.env
nano .env
```

In `.env`, set your staging addresses:

```text
API_DOMAIN=api-staging.vera.app
WEB_DOMAIN=staging.vera.app
WEB_SOURCE=../../web
```

Save (`Ctrl+O`, `Enter`, `Ctrl+X`). Then `nano backend.env` and fill in, from your note:

| Line | Value |
| --- | --- |
| `APP_ENV` | `staging` |
| `DATABASE_URL` | staging DATABASE_URL (Part 3.4) |
| `DB_MAX_CONNS` | leave `5`. The API and worker each open this many plus one, and Supabase's session pooler allows 15 in total by default |
| the three keys | staging keys (Part 11) |
| `CORS_ORIGINS` | `https://staging.vera.app` |
| `CHECKOUT_RETURN_URLS` | `vera://checkout/done,https://staging.vera.app/checkout/done` |
| `RESEND_API_KEY`, `EMAIL_FROM` | Part 7 |
| `PAYSTACK_SECRET_KEY` | the `sk_test_` key (Part 8) |
| `CLOUDINARY_*` | Part 9 |
| `ANTHROPIC_API_KEY` | Part 10 |
| `NOMINATIM_USER_AGENT` | `Vera (your contact email)` |

Leave the rest as it is. These two files are ignored by git and stay on the server; keep a copy of `backend.env` in your password manager.

### 12.2 Build and start

```bash
docker compose build                 # 5–10 minutes the first time
docker compose run --rm migrate      # creates the database tables
docker compose up -d                 # starts everything in the background
docker compose ps                    # caddy, redis, api, worker, web: running
```

### 12.3 Check it

```bash
curl https://api-staging.vera.app/health
curl https://api-staging.vera.app/ready
```

You want `"status":"ok"`, then `"postgres":"up","redis":"up"`. Open **https://staging.vera.app** in a browser.

If something's off:

```bash
docker compose logs api worker --tail 50   # v2 names any missing or wrong setting
docker compose logs caddy --tail 50        # certificate problems
```

See [Troubleshooting](#troubleshooting) for the usual causes.

### 12.4 Point Paystack's webhook at the API

Back in Paystack, **Settings → API Keys & Webhooks** (Test Mode):

- **Test Webhook URL:** `https://api-staging.vera.app/v2/webhooks/paystack` → **Save**.

Then let Vera pay organizers out by itself. In Paystack's transfer approval settings, turn off **Confirm transfers before sending** (Paystack asks for a one-time code to confirm). With it on, every withdrawal fails, because Paystack waits for a code nobody types in. This lets anyone holding your secret key send money from your Paystack balance, so keep the key only in `backend.env` and your password manager.

### 12.5 Try it end to end

On **https://staging.vera.app**: sign up (the code arrives by email), set a profile picture, create and publish an event with a paid ticket, and buy it using one of the **test cards** on Paystack's "Test Payments" docs page. You should get a receipt email, and the ticket should appear.

Staging starts empty. (The demo seeder, `cmd/demoseed`, only runs against a local development database, on purpose; create a few real events instead.)

---

## Part 13 — The mobile app (Expo, Apple, Google)

**Installed builds can't switch to v2 with an over-the-air update.** v2's app adds native code (secure token storage), drops some (background location), changes permissions and only accepts signed updates. Every phone needs a new build. Vera hasn't launched, so that's your testers.

### 13.1 Expo

The project already exists on Expo under **wknd-projects**. On your computer, in the mobile repo:

```bash
eas login
eas whoami          # should show your account, with access to wknd-projects
```

### 13.2 Raise the version

In `app.json`, change `"version": "1.0.0"` to `"1.1.0"`. Updates are matched to builds by version, so the old v1 builds will never be offered v2's code.

### 13.3 Point each build at its API

In `eas.json`, add an `env` block to each profile:

```json
"preview": {
  "distribution": "internal",
  "channel": "preview",
  "env": { "EXPO_PUBLIC_API_BASE_URL": "https://api-staging.vera.app/v2" },
  "android": { "buildType": "apk" }
},
"production": {
  "autoIncrement": true,
  "channel": "production",
  "env": { "EXPO_PUBLIC_API_BASE_URL": "https://api.vera.app/v2" }
}
```

The address must end in `/v2`. Commit the change.

### 13.4 Android test build (free)

```bash
eas build --profile preview --platform android
```

Free builds queue behind paid ones; it can take a while. When it finishes, EAS gives a link and QR code: open it on an Android phone and install the APK (allow "install unknown apps" when asked).

### 13.5 iPhone test build (needs Apple's developer program)

1. Join at **developer.apple.com/programs** ($99/year; approval can take a day or two).
2. Run:
   ```bash
   eas device:create        # register each tester's iPhone (they open a link on the phone)
   eas build --profile preview --platform ios
   ```
   Sign in with your Apple ID when asked and let EAS create the certificates.
3. Testers install from the link EAS gives.

(For a wider test, use TestFlight instead: build with `--profile production` and `eas submit -p ios`.)

### 13.6 Store releases (later)

- **App Store:** in **App Store Connect** → **Apps** → **+** → **New App** (bundle ID `com.ezimorahtobenna.vera`), then `eas build --profile production --platform ios` and `eas submit -p ios`.
- **Google Play:** in **Play Console** ($25 once) → **Create app**. Create a service account key for EAS (Play Console → **Setup → API access**, follow EAS's prompt), then `eas build --profile production --platform android` and `eas submit -p android`.

### 13.7 Over-the-air updates

Small JavaScript changes can go out without a new build, signed with the key in the mobile repo's `keys/` folder:

```bash
eas update --channel preview --private-key-path keys/private-key.pem
```

Keep `keys/private-key.pem` in your password manager: without it you can't publish updates until you ship a new store build. The free plan covers 1,000 monthly users.

---

## Part 14 — Production

The same steps, with paid or production resources. Do this when staging has been tested end to end.

### 14.1 Supabase Pro

1. In Supabase, create a new organization **Vera**, plan **Pro** ($25/month, add a card).
2. **Organization → Billing**: confirm **Spend cap** is **on**. With it on, you never pay more than the plan.
3. Create the project **vera-production** in **Frankfurt** inside this organization, then repeat **Parts 3.2–3.4** for it.
4. Later, when you want restores to any minute: **Project Settings → Add-ons → Point in time recovery** (extra cost).

### 14.2 Get the live keys

You keep the same server, so there's nothing new to buy here. Collect these into your note first:

| Repeat | Changes for production |
| --- | --- |
| Part 7 (Resend) | A second API key, `vera-production`; the same verified domain |
| Part 8 (Paystack) | Once verified, switch to **Live Mode** and copy the **Live Secret Key** (`sk_live_`) |
| Part 9 (Cloudinary) | Same keys, or a separate free account to keep the credits apart |
| Part 10 (Anthropic) | A second key, `vera-production`, and a monthly limit you're comfortable with |
| Part 11 (keys) | A **fresh** set: run `go run ./cmd/keygen` again |

### 14.3 Switch the server over

The server runs one Vera at a time, so from here the staging addresses stop working and testers need the production build. Vera starts again on the empty production database; staging's test events and accounts stay behind.

1. **DNS (Part 5):** add `api` and `@` (the bare domain) → server IP, and `admin` if you run the admin. Wait until `dig +short` shows the server's IP for each.
2. On the server, keep a copy of the staging settings:

```bash
cd ~/backend-v2/deploy
cp .env .env.staging && cp backend.env backend.env.staging
chmod 600 .env.staging backend.env.staging
```

3. In `.env`: `API_DOMAIN=api.vera.app`, `WEB_DOMAIN=vera.app`, and `ADMIN_DOMAIN=admin.vera.app` if you run the admin.
4. In `backend.env`: `APP_ENV=production`, the production `DATABASE_URL`, the fresh signing keys, the live Paystack key, the new Resend and Anthropic keys, `https://vera.app` in `CORS_ORIGINS`, `vera://checkout/done,https://vera.app/checkout/done` in `CHECKOUT_RETURN_URLS`, and `ADMIN_URL=https://admin.vera.app` if you run the admin.
5. Restart on the new settings:

```bash
docker compose down
docker compose build
docker compose run --rm migrate
docker compose up -d
```

6. Check it as in [12.3](#123-check-it), with the new addresses.
7. In Paystack's **Live Mode**, set the webhook to `https://api.vera.app/v2/webhooks/paystack`, and turn off **Confirm transfers before sending** as in [12.4](#124-point-paystacks-webhook-at-the-api).
8. **Mobile (Part 13):** `eas build --profile production` (already points at `https://api.vera.app/v2`).
9. Let the admin team in again: the list of who may enter lives in the database, and this one is new.

Then buy one real, cheap ticket and withdraw the money before you tell anyone.

If you later want staging running alongside production, that takes a second small server (about €6.49 a month more), set up from Part 4 with the staging copies above. It isn't needed to launch.

---

### The admin

The team approves banners and sets ad prices in a separate site, from the **admin** repo. To add it:

1. Point a DNS record at the server, as in Part 5: `admin-staging.vera.app` for now, `admin.vera.app` in production. Use that address in the steps below.
2. Give the **admin** repo a deploy key the way you did for the web (Part 6.4): make `~/.ssh/vera_admin`, add its `.pub` half on GitHub, and add a `github-admin` entry to `~/.ssh/config`. Then clone it next to the others: `git clone git@github-admin:<owner>/admin.git ~/admin`.
3. In `deploy/.env`, add:

```text
ADMIN_DOMAIN=admin-staging.vera.app
COMPOSE_PROFILES=admin
```

4. In `backend.env`, set `ADMIN_URL=https://admin-staging.vera.app`, then `docker compose build && docker compose up -d`.
5. Let each person in. They need a Vera account first:

```bash
docker compose run --rm api /admin grant ada@example.com
docker compose run --rm api /admin list
```

`/admin revoke` takes someone off straight away.

---

## Part 15 — Releasing a new version

On the server, after pushing to the `v2` and `web-v2` branches:

```bash
cd ~/backend-v2 && git pull
cd ~/web && git pull
cd ~/backend-v2/deploy
docker compose build
docker compose run --rm migrate
docker compose up -d
docker image prune -f        # old builds would slowly fill the disk
```

If the admin runs here too, `cd ~/admin && git pull` before building.

There are a few seconds of restart; the apps reconnect on their own. Once the server is production there's no staging in front of it, so try each release on your computer first, and release at a quiet hour rather than during an event.

---

## Part 16 — Keeping the bill flat

| Platform | Free allowance | At the limit | What to do |
| --- | --- | --- | --- |
| Supabase | Free: 500 MB, pauses when idle. Pro: 8 GB | The Pro **spend cap** blocks extra charges | Leave the cap on; watch **Reports → Database size** |
| OVHcloud | None; flat monthly price | Nothing to exceed but the machine's size | Resize only when CPU or memory stays high (`docker stats`) |
| Resend | 100 emails a day, 3,000 a month | **Sending stops for the day**: sign-in codes don't arrive | Move to Pro ($20/month flat) before ~80 sign-ins a day: **Resend → Usage** |
| Cloudinary | 25 credits a month (≈1 GB each of storage, bandwidth or resizing) | Free plan is limited, not billed | Watch **Dashboard → Usage**; resized images would stretch it (follow-up below) |
| Anthropic | None; prepaid credit | Assistant pauses when credit or the monthly limit runs out | Top up by hand; keep auto-reload off |
| Expo | ~15 iOS + 15 Android builds a month; updates for 1,000 users | No overage: builds wait for next month | Build less often; $19/month only if you pass 1,000 update users |
| Paystack | No monthly fee | Per-transaction fees, priced into tickets | — |
| Open-Meteo | Free for non-commercial use | — | Off (`WEATHER_BASE_URL=off`) until you check their terms |

Check these usage pages once a month; it takes five minutes.

---

## Part 17 — Retiring v1

Once testers are on the new builds and the web is on v2:

1. Stop the v1 Node server wherever it runs.
2. Export MongoDB once for your records.
3. Shut down MongoDB and revoke v1's keys: its Paystack keys (roll them in Paystack), Cloudinary, email, and the Mongo user.

v1's dependencies have known security advisories, so don't leave it running.

---

## Troubleshooting

| Symptom | Likely cause | Fix |
| --- | --- | --- |
| `api` keeps restarting; logs say `invalid configuration` | A setting missing or wrong; the log names it | Fix it in `backend.env`, then `docker compose up -d` |
| `DATABASE_URL: sslmode must be require…` | `?sslmode=require` missing | Add it to the end of the URL |
| Database connection refused or `prepared statement … does not exist` | Transaction pooler (port 6543) | Use the **Session pooler** URL, port 5432 |
| `/ready` shows postgres down after a quiet week (staging) | Supabase Free paused the project | Supabase → the project → **Restore** |
| Browser warns about the certificate; Caddy logs `challenge failed` | DNS not pointing at the server yet, or ports 80/443 closed | Check `dig +short`, then `sudo ufw status` (6.3) |
| Sign-in codes don't arrive | Domain not verified in Resend, or the free 100-a-day cap hit | **Resend → Domains** shows Verified; **Usage** shows the count |
| Logs say `MaxClientsInSessionMode` or `max clients reached` | More database connections than the pooler allows | Keep `DB_MAX_CONNS=5`, or raise **Pool Size** in Supabase's database settings |
| Withdrawals fail; the worker logs `Paystack wants an OTP for transfers` | Transfer confirmation is still on | Turn it off in Paystack (12.4) |
| Paid tickets stay pending | Paystack webhook not set, or test/live mismatch | Webhook URL in the same mode as the key (12.4) |
| `PAYSTACK_SECRET_KEY is a live key; use a test key` | Live key on staging | Use `sk_test_` outside production |
| `Permission denied (publickey)` logging in to the server | Your SSH key isn't on it | Use the console or rescue mode in OVHcloud's Control Panel to add it (6.1) |
| App can't reach the API | Build made without `EXPO_PUBLIC_API_BASE_URL`, or it doesn't end in `/v2` | Fix `eas.json` (13.3) and rebuild |

---

## Follow-ups that would lower costs further

- **Smaller images.** The app shows pictures at full size. Asking Cloudinary for resized, compressed versions (`w_800,f_auto,q_auto`) would cut its bandwidth several times over.
- **A second email route.** v2 only speaks Resend. Adding plain SMTP would let Brevo's free 300 emails a day (or Amazon SES at about $0.10 per 1,000) carry sign-in codes.
- **Visitors' addresses from the web.** The web calls the API from its own server and doesn't pass on the visitor's IP, so v2's per-network sign-in limit sees all web visitors as one network. The web should forward it.
