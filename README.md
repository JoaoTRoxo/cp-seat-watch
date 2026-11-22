# cp-seat-watch

Watches a sold-out CP train and pings Telegram the second a seat opens, with a
link straight to that train's booking page. With a Green Rail Pass it can book
the free reservation for you.

```
$ python3 cp_watch.py --check
2026-11-15  (1 trains in window)
  ✅ 15:39→17:33 IC    523 €22.20

2026-11-16  (1 trains in window)
  ⏳ 15:39→17:33 IC    523 €22.20  pass window opens 15 Nov 15:39
```

## What it does and doesn't do

**Does:** checks availability every ~7s using the same public `travel-api` the
cp.pt website uses (one small JSON request per date, no browser), filters to
your trains, and sends a Telegram message when a trip flips to bookable. It
only alerts on the change, so you don't get a message on every poll.

**One limit of the public search:** it says whether a train is *on sale*, not
how many seats are left. CP only finds out if there's a seat when it builds a
cart, so a full train can still show ✅. Auto-reserve handles this by trying
the cart (below). In alert-only mode, the "seat available" message can arrive
for a train that's actually full.

**Doesn't:** pay for a ticket. A paid ticket goes through 3-D Secure, and the
bank's code goes to your phone, so no script can finish it. The alert opens
the booking page for that exact train. A seat in your cart is held for 15
minutes.

## Green Rail Pass

`"green_pass": true` switches the watcher into pass mode:

- **Reservations are free**, so there's no payment step, and the watcher can
  book them itself (`auto_reserve`).
- **They can only be made within 24 hours of departure** (CP's rule). Earlier
  departures show as ⏳ and the log says when the window opens:

```
reservation window for 2026-11-16 15:39 opens 15 Nov 15:39
```

You get **two reservations per day**. A reservation can be **cancelled up to
15 minutes before departure**, which is where freed seats come from, so it
pays to keep polling. Auto-reserve books at most one train per day for the
configured journey.

## Setup

### 1. Telegram bot (2 minutes)

1. In Telegram, message **@BotFather** → `/newbot` → pick a name → copy the token
   (looks like `123456789:AAH...`).
2. Open your new bot and send it any message (e.g. `hi`).
3. Get your chat id:

```bash
curl -s "https://api.telegram.org/bot<TOKEN>/getUpdates" | grep -o '"chat":{"id":[-0-9]*'
```

The number after `"id":` is your `chat_id`.

### 2. Config

```bash
cp config.example.json config.json
```

```jsonc
{
  "journey": {
    "origin": "Lisboa Oriente",
    "destination": "Coimbra-B",
    // or: "dates": { "mode": "range", "from": "2026-11-14", "to": "2026-11-16" }
    "dates": { "mode": "next_days", "days": 2 },
    "weekdays": ["Sun"],                 // optional: only these days ([] = every day)
    "time_window": ["15:30", "15:50"],   // departures to consider
    "services": ["IC"],                  // [] = any train type
    "train": ["523"],                    // optional: pin exact train numbers
    "green_pass": true,                  // Green Rail Pass: 24h reservation rule
    "travel_class": 2,
    "passengers": 1
  },
  "auto_reserve": false,                 // book the €0 pass reservation itself
  "cp_card": "2023…",                    // number on your CP card (for the pass)
  "passenger": {                         // the traveller, as on the ticket
    "name": "…", "id_type": "CC", "id_designation": "Cartão de Cidadão",
    "id_number": "…", "mobile": ""
  },
  "poll": {
    "interval_seconds": 7,               // retry the cart this often
    "jitter_seconds": 1,                 // small random spread
    "active_hours": ["06:30", "23:30"]   // don't hammer the API at night
  },
  "telegram": { "bot_token": "123456:AAH...", "chat_id": "123456789" },
  "language": "en"
}
```

With a pass, `next_days: 2` is enough: only today and tomorrow can be inside
the 24 h window. Not sure of a station name? Run `python3 cp_watch.py --stations porto`.

### 3. Test

```bash
python3 cp_watch.py --test-telegram
python3 cp_watch.py --check     # table of your trains + current availability
```

## Auto-reserve (Green Rail Pass)

`cp_reserve.py` logs in the way the website does (authorization code + PKCE; CP
has no password grant). It then runs the website's own checkout for a €0 sale:
cart → traveller → Green Rail Pass discount (your `cp_card`) → buyer details →
confirm.

```bash
python3 cp_reserve.py --login      # prompts once; password is never stored
python3 cp_reserve.py --whoami     # sanity check what CP returns
python3 cp_reserve.py --probe      # builds the cart, applies the pass, then cancels
python3 cp_reserve.py --reserve    # same, but confirms the €0 reservation
```

Both pick the next departure that matches `config.json`; use `--date`,
`--departure HH:MM` or `--train N` to choose another one. `--probe` writes
`probe.json` and never books anything.

Then turn it on in the watcher:

```json
"auto_reserve": true
```

On each poll, while a matching train is inside the 24 h window:

| CP's answer | what happens |
|---|---|
| cart built, pass makes it €0 | confirmed. "✅ Seat reserved" with carriage/seat and reference; no more tries for that day |
| cart refused (train full) | one silent "⏳ Train full — watching", then it retries every poll until a seat frees up |
| you already hold a reservation on that train | cart cancelled, one quiet "ℹ️ You already have this train"; stops for that day |
| pass refused / API error | cart cancelled, "⚠️ Auto-reserve failed" with the reason; gives up after 3 of these |
| login expired, nothing saved | one "🔑 CP login expired" message with the manual booking link; resumes after a new `--login` |

**Sessions.** CP ends every login **30 minutes** after you sign in.
Refreshing the token doesn't extend it (seen on 2026-11-15: the last refresh
came back with 1 second left). `session.json` (mode 600) holds the current
tokens, and a running watcher picks up a new `--login` without a restart. To
run longer than 30 minutes unattended, let it log in again by itself:

```bash
python3 cp_reserve.py --login --remember   # also saves the password
python3 cp_reserve.py --forget             # deletes it
```

`--remember` saves your email and password **in plain text** to
`~/.config/cp-seat-watch/credentials.json` (mode 600, only your user can read
it). `CP_USER`/`CP_PASS` environment variables work the same way. Decide
whether that's worth it for you; without it, the watcher messages you when
the session ends and waits for a new `--login`.

## Run it

```bash
python3 cp_watch.py             # forever, foreground
```

As a systemd user service (no sudo; survives reboots with lingering on):

```bash
mkdir -p ~/.config/systemd/user
cp cp-seat-watch.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now cp-seat-watch
journalctl --user -u cp-seat-watch -f
```

The unit assumes the repo is at `~/cp-seat-watch`. A laptop only watches while
it's awake.

## Tests

```bash
python3 -m unittest discover -s tests -v
```

The tests run the whole booking flow against a fake CP: a local server that
plays Keycloak and the ticketing API. They cover booking in the website's call
order, full trains, a refused pass, server errors, token refresh, expired
sessions, re-login, keepalive, alert de-duplication, the 24 h window and the
weekday filter. They never touch cp.pt.

## What's verified against the real CP, and what isn't

- **Verified:** search and filtering (live), login, cart creation with seat
  allocation, and the pass discount. `--probe` on 2026-11-10 built a cart for
  IC 521 and got carriage 21 seat 67; applying the pass with the CP card
  brought it to **€0,00** ("Passe Ferrov. Verde").
- **Catching freed seats works.** On 2026-11-15, IC 620 (Coimbra-B 18:56 →
  Santa Apolónia) was sold out. A dry run sending the cart request every ~7 s
  got a seat 8 times between 15:17 and 15:46, starting five minutes in. Some
  of those were probably the same seat, released and caught again. Each time
  the cart was built with a seat. The pass step then said "You have already
  booked this train on the selected date" (`SIV:BSC:5151`), because the
  traveller had booked by phone meanwhile, and the cart was cancelled. Logging
  in again by itself with `--remember` also worked when CP ended the session.
- **Not yet run against the real CP:** the final confirm (`/client` then
  `/confirm`). It copies what the website's checkout code sends for a €0
  sale and passes against the fake CP, but the first real `--reserve` is the
  real test.
- **Full trains:** CP refuses the cart with HTTP 500, worded either "There
  are not enough seats available for the complete request" (`WS:RES:116`) or
  "There are no seats available in the class you selected" (`WS:RES:114`).
  Both were seen on 2026-11-15. Those, and any 4xx except 429, count as "full,
  keep trying". Other 5xx replies and 429 count as errors.

## Notes

- **Sales open 60 days ahead** (24 hours for Green Rail Pass reservations).
- The API keys are the ones cp.pt ships to every visitor in
  `https://www.cp.pt/fe-config.json`. The script reads them again at startup
  and falls back to built-in copies, so it keeps working if they change.
- The default poll is **7 s**, so a full train gets its cart retried ~500 times
  an hour (a search plus a cart attempt per poll, ~1,000 requests/h). That is
  well above what one browser tab does, and CP's terms call that kind of use
  abusive, so a temporary IP block is possible. It is the rate the author's
  2026-11-15 dry run used successfully for 30 minutes. Raise
  `interval_seconds` if you want to be gentler.
- `state.json` remembers what it has already alerted about or booked, so a
  restart won't notify you again for the same seat. Past days are pruned.
- `config.json`, `session.json`, `state.json`, `probe.json` and
  `confirmed.json` hold personal data and are git-ignored.
