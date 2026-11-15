#!/usr/bin/env python3
"""
cp-seat-watch — watches Comboios de Portugal (cp.pt) for a seat on a sold-out
train and pings you on Telegram the moment one opens up. With a Green Rail Pass
and `"auto_reserve": true` it books the free reservation itself.

It talks to the same public travel-api the cp.pt website uses, so it does not
need a browser and costs one small JSON request per date per poll.

Usage:
    python3 cp_watch.py --check          # show current availability, no alerts
    python3 cp_watch.py --once           # one poll, send alerts if any
    python3 cp_watch.py                  # run forever
    python3 cp_watch.py --test-telegram  # verify bot credentials
    python3 cp_watch.py --stations porto # look up station names
"""

from __future__ import annotations

import argparse
import html
import json
import random
import re
import sys
import time
import unicodedata
import urllib.error
import urllib.parse
import urllib.request
from datetime import date, datetime, timedelta
from pathlib import Path

BASE_DIR = Path(__file__).resolve().parent

# Fallback values, used only if https://www.cp.pt/fe-config.json cannot be read.
# These are the public keys the website itself ships to every browser.
FALLBACK_API = {
    "travelApiUrl": "https://api-gateway.cp.pt/cp/services/travel-api",
    "travelApiKey": "ca3923e4-1d3c-424f-a3d0-9554cf3ef859",
    "ticketingApiUrl": "https://api-gateway.cp.pt/cp/services/ticketing-api",
    "ticketingApiKey": "12547ba7-8c45-45ee-948a-c03cf5be03d1",
    "xcck": "1483ea620b920be6328dcf89e808937a",
    "xccs": "74bd06d5a2715c64c2f848c5cdb56e6b",
}

UA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"

# quantity "type" values used by the travel API: 1 = adult, 2 = child
PASSENGER_TYPE = {"adult": 1, "child": 2}

WEEKDAYS = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"]

# A free Green Rail Pass reservation needs the departure to be less than 24 h away.
GREEN_WINDOW = timedelta(hours=24)


# --------------------------------------------------------------------------- #
# small helpers
# --------------------------------------------------------------------------- #

def log(msg: str) -> None:
    print(f"[{datetime.now():%Y-%m-%d %H:%M:%S}] {msg}", flush=True)


def strip_accents(s: str) -> str:
    return "".join(
        c for c in unicodedata.normalize("NFD", s) if unicodedata.category(c) != "Mn"
    )


def norm(s: str) -> str:
    return re.sub(r"[^a-z0-9]+", " ", strip_accents(s).lower()).strip()


def http_json(url: str, headers: dict, payload: dict | None = None, timeout: int = 30):
    data = None
    if payload is not None:
        data = json.dumps(payload).encode()
        headers = {**headers, "Content-Type": "application/json"}
    req = urllib.request.Request(url, data=data, headers=headers)
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return json.loads(r.read().decode())


def fe_config() -> dict:
    """The website's public API config, falling back to built-in keys."""
    try:
        req = urllib.request.Request(
            "https://www.cp.pt/fe-config.json", headers={"User-Agent": UA}
        )
        with urllib.request.urlopen(req, timeout=20) as r:
            live = json.loads(r.read().decode())
        return {**FALLBACK_API, **{k: live[k] for k in FALLBACK_API if live.get(k)}}
    except Exception as e:  # noqa: BLE001
        log(f"could not refresh API config ({e}); using built-in keys")
        return dict(FALLBACK_API)


# --------------------------------------------------------------------------- #
# CP travel API (public, no login)
# --------------------------------------------------------------------------- #

class CP:
    def __init__(self, lang: str = "en", fe: dict | None = None):
        self.lang = lang.upper()
        self.fe = fe or fe_config()
        self.base = self.fe["travelApiUrl"].rstrip("/")
        self.headers = {
            "X-Api-Key": self.fe["travelApiKey"],
            "x-cp-connect-id": self.fe["xcck"],
            "x-cp-connect-secret": self.fe["xccs"],
            "Accept": "application/json",
            "User-Agent": UA,
            "Referer": "https://www.cp.pt/",
        }
        self._stations: list[dict] | None = None

    def stations(self) -> list[dict]:
        if self._stations is None:
            self._stations = http_json(f"{self.base}/stations", self.headers)
        return self._stations

    def station_code(self, name: str) -> str:
        """Resolve a station name to its CP code, tolerating accents/spelling."""
        target = norm(name)
        exact = [s for s in self.stations() if norm(s["designation"]) == target]
        if exact:
            return exact[0]["code"]
        partial = [s for s in self.stations() if target in norm(s["designation"])]
        if len(partial) == 1:
            return partial[0]["code"]
        if not partial:
            raise SystemExit(f"Station not found: {name!r}. Try `--stations {name}`.")
        options = ", ".join(f"{s['designation']} ({s['code']})" for s in partial[:10])
        raise SystemExit(f"Ambiguous station {name!r}: {options}")

    def search(self, origin: str, destination: str, day: date, cls: int, pax: int):
        """Mirror of the request the cp.pt search form makes."""
        is_today = day == date.today()
        start = datetime.now().strftime("%H:%M") if is_today else "00:00"
        body = {
            "arrivalStationCode": destination,
            "classes": [cls],
            "configID": 200,
            "departureStationCode": origin,
            "lang": self.lang,
            "quantities": [{"quantity": pax, "type": PASSENGER_TYPE["adult"]}],
            "returnDate": None,
            "returnTimeLimit": {"endTime": "23:59", "limitType": 0, "startTime": "00:00"},
            "saleableOnly": False,
            "searchType": 3,
            "services": [],
            "timeLimit": {
                "endTime": "23:59",
                "limitType": 2 if is_today else 0,
                "startTime": start,
            },
            "travelDate": day.isoformat(),
            "username": "sivNetticket",
        }
        res = http_json(f"{self.base}/journeys", self.headers, body, timeout=40)
        return res.get("outwardTrip") or []


# --------------------------------------------------------------------------- #
# trip inspection
# --------------------------------------------------------------------------- #

def train_number(trip: dict) -> str:
    secs = trip.get("travelSections") or []
    if secs:
        return str(secs[0].get("trainNumber") or "?")
    return "?"


def service_of(trip: dict) -> str:
    return trip.get("services") or (trip.get("travelSections") or [{}])[0].get(
        "serviceCode", {}
    ).get("code", "?")


def price_of(trip: dict, cls: int) -> tuple[int | None, int | None]:
    """Return (regular, cheapest promo) in cents for the given class."""
    prices = [p for p in trip.get("basePrices") or [] if p.get("travelClass") == cls]
    if not prices:
        return None, None
    regular = [p["centsValue"] for p in prices if p.get("priceType") in (1, 100)]
    promo = [p["centsValue"] for p in prices if p.get("priceType") not in (1, 100)]
    return (
        min(regular) if regular else None,
        min(promo) if promo else None,
    )


def minutes(hhmm: str) -> int:
    h, m = hhmm.split(":")[:2]
    return int(h) * 60 + int(m)


def in_window(hhmm: str, window: list[str]) -> bool:
    lo, hi = minutes(window[0]), minutes(window[1])
    t = minutes(hhmm)
    if lo <= hi:
        return lo <= t <= hi
    return t >= lo or t <= hi  # window crossing midnight


def available(trip: dict, cls: int) -> bool:
    """What the public search says. It can't see seat counts: when the search
    says yes but the train is full, only creating a cart finds out."""
    if not trip.get("saleableOnline"):
        return False
    reg, promo = price_of(trip, cls)
    return reg is not None or promo is not None


def departure_dt(day: date, hhmm: str) -> datetime:
    h, m = (int(x) for x in hhmm.split(":")[:2])
    return datetime.combine(day, datetime.min.time()).replace(hour=h, minute=m)


def booking_link(origin: str, dest: str, day: date, cls: int, pax: int,
                 index: int | None, lang: str) -> str:
    q = {
        "passageiros": str(pax),
        "selectedClass": str(cls),
        "startDate": day.isoformat(),
        "departureStation": origin,
        "arrivalStation": dest,
    }
    if index is not None:
        q["detalheIdaIndex"] = str(index)
    return f"https://www.cp.pt/{lang}/resultado-pesquisa?" + urllib.parse.urlencode(q)


# --------------------------------------------------------------------------- #
# telegram
# --------------------------------------------------------------------------- #

def telegram(token: str, chat_id: str, text: str, silent: bool = False) -> bool:
    if not token or not chat_id:
        return False
    url = f"https://api.telegram.org/bot{token}/sendMessage"
    payload = {
        "chat_id": chat_id,
        "text": text,
        "parse_mode": "HTML",
        "disable_notification": silent,
        "disable_web_page_preview": True,
    }
    try:
        req = urllib.request.Request(
            url,
            data=json.dumps(payload).encode(),
            headers={"Content-Type": "application/json"},
        )
        with urllib.request.urlopen(req, timeout=20) as r:
            return json.loads(r.read().decode()).get("ok", False)
    except urllib.error.HTTPError as e:
        log(f"telegram error {e.code}: {e.read().decode()[:200]}")
    except Exception as e:  # noqa: BLE001
        log(f"telegram error: {e}")
    return False


def money(cents: int | None) -> str:
    return "—" if cents is None else f"€{cents / 100:.2f}"


# --------------------------------------------------------------------------- #
# watcher
# --------------------------------------------------------------------------- #

# auto-reserve gives up on a train after this many real failures (pass refused,
# confirm failed, API errors). "Cart refused" — the train is full — never counts.
MAX_RESERVE_ERRORS = 3


class Watcher:
    def __init__(self, cfg: dict, cp: CP | None = None):
        self.cfg = cfg
        j = cfg["journey"]
        self.lang = cfg.get("language", "en")
        self.cp = cp or CP(self.lang)
        self.origin = self.cp.station_code(j["origin"])
        self.dest = self.cp.station_code(j["destination"])
        self.origin_name = j["origin"]
        self.dest_name = j["destination"]
        self.cls = int(j.get("travel_class", 2))
        self.pax = int(j.get("passengers", 1))
        self.window = j.get("time_window") or ["00:00", "23:59"]
        self.services = {s.upper() for s in (j.get("services") or [])}
        self.train_filter = {str(t) for t in (j.get("train") or [])}
        self.weekdays = {str(d).lower()[:3] for d in (j.get("weekdays") or [])}
        bad = self.weekdays - set(WEEKDAYS)
        if bad:
            raise SystemExit(f"Unknown weekday(s) {sorted(bad)}; use Mon..Sun.")
        self.green = bool(j.get("green_pass"))
        self.auto_reserve = bool(cfg.get("auto_reserve"))
        self.poll = cfg.get("poll", {})
        self.tg = cfg.get("telegram", {})
        self.state_path = BASE_DIR / cfg.get("state_file", "state.json")
        self.state = self._load_state()
        self._reserver = None

    # -- state ------------------------------------------------------------- #

    def _load_state(self) -> dict:
        try:
            state = json.loads(self.state_path.read_text())
        except Exception:  # noqa: BLE001
            state = {}
        state.setdefault("alerts", {})
        state.setdefault("reserved_days", {})
        state.setdefault("started", datetime.now().isoformat(timespec="seconds"))
        return state

    def _save_state(self) -> None:
        tmp = self.state_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.state, indent=2))
        tmp.replace(self.state_path)

    def _prune_state(self) -> None:
        today = date.today().isoformat()
        self.state["alerts"] = {
            k: v for k, v in self.state["alerts"].items() if k.split("|")[0] >= today
        }
        self.state["reserved_days"] = {
            k: v for k, v in self.state["reserved_days"].items() if k >= today
        }

    # -- dates ------------------------------------------------------------- #

    def dates(self) -> list[date]:
        spec = self.cfg["journey"]["dates"]
        today = date.today()
        if spec.get("mode") == "range":
            start = max(date.fromisoformat(spec["from"]), today)
            end = date.fromisoformat(spec["to"])
        else:
            start = today
            end = today + timedelta(days=int(spec.get("days", 7)) - 1)
        # cp.pt sells at most 60 days ahead
        end = min(end, today + timedelta(days=60))
        out, d = [], start
        while d <= end:
            if not self.weekdays or WEEKDAYS[d.weekday()] in self.weekdays:
                out.append(d)
            d += timedelta(days=1)
        return out

    # -- filtering --------------------------------------------------------- #

    def matches(self, trip: dict) -> bool:
        dep = trip.get("departureTime") or ""
        if not dep or not in_window(dep, self.window):
            return False
        svc = service_of(trip).upper()
        if self.services and not any(s in svc for s in self.services):
            return False
        if self.train_filter and train_number(trip) not in self.train_filter:
            return False
        return True

    def scan(self) -> list[dict]:
        """Every train that matches the filters, one search per date."""
        rows = []
        now = datetime.now()
        for day in self.dates():
            try:
                trips = self.cp.search(self.origin, self.dest, day, self.cls, self.pax)
            except Exception as e:  # noqa: BLE001
                log(f"{day}: search failed ({e})")
                continue
            for idx, trip in enumerate(trips):
                if not self.matches(trip):
                    continue
                dep = trip["departureTime"]
                dep_dt = departure_dt(day, dep)
                if dep_dt <= now:
                    continue
                rows.append({
                    "date": day,
                    "index": idx,
                    "trip": trip,
                    "service": service_of(trip),
                    "key": f"{day.isoformat()}|{train_number(trip)}|{dep}",
                    "departure": dep_dt,
                    # Green Rail Pass reservations only exist <24 h before departure
                    "opens": dep_dt - GREEN_WINDOW if self.green else None,
                    "available": available(trip, self.cls),
                })
        return rows

    # -- one pass ---------------------------------------------------------- #

    def check(self) -> list[dict]:
        hits, pending = [], []
        now = datetime.now()
        self._prune_state()
        for row in self.scan():
            day_key = row["date"].isoformat()
            if self.auto_reserve and day_key in self.state["reserved_days"]:
                continue  # already holding a seat for this journey that day
            if row["opens"] and row["opens"] > now:
                pending.append((row["opens"], row["date"], row["trip"]["departureTime"]))
                continue

            st = self.state["alerts"].setdefault(row["key"], {})
            if st.get("reserved"):
                continue
            if not row["available"]:
                st["available"] = False
                continue

            hits.append(row)
            if self.auto_reserve:
                self._try_reserve(row, st)
            elif not st.get("available"):
                self._alert(row)
                st["alerted_at"] = now.isoformat(timespec="seconds")
            st["available"] = True

        self._save_state()
        if not hits and pending:
            opens, day, dep = min(pending)
            log(f"reservation window for {day} {dep} opens {opens:%d %b %H:%M}")
        return hits

    # -- messages ---------------------------------------------------------- #

    def _send(self, text: str, silent: bool = False) -> None:
        if self.tg.get("bot_token") and self.tg.get("chat_id"):
            ok = telegram(self.tg["bot_token"], self.tg["chat_id"], text, silent)
            log("telegram sent" if ok else "TELEGRAM FAILED")
        else:
            log("(telegram not configured — printing instead)")
            plain = re.sub(r'<a href="([^"]+)">([^<]*)</a>', r"\2 \1", text)
            print(html.unescape(re.sub(r"<[^>]+>", "", plain)), flush=True)

    def _trip_line(self, row: dict) -> str:
        t, day = row["trip"], row["date"]
        wn = WEEKDAYS[day.weekday()].title()
        return (f"{wn} {day:%d %b} · <b>{t.get('departureTime')} → "
                f"{t.get('arrivalTime')}</b>\n"
                f"{row['service']} {train_number(t)} · "
                f"{'1st' if self.cls == 1 else '2nd'} class\n"
                f"{html.escape(self.origin_name)} → {html.escape(self.dest_name)}")

    def _link(self, row: dict) -> str:
        return booking_link(self.origin, self.dest, row["date"], self.cls, self.pax,
                            row["index"], self.lang)

    def _alert(self, row: dict) -> None:
        reg, promo = price_of(row["trip"], self.cls)
        if self.green:
            price = "€0 · Green Rail Pass"
        else:
            price = money(promo) if promo is not None else money(reg)
            if promo is not None and reg is not None and promo < reg:
                price += f" (was {money(reg)})"
        log(f"AVAILABLE {row['key']} {price}")
        self._send(f"🚆 <b>Seat available</b>\n{self._trip_line(row)} · {price}\n\n"
                   f'<a href="{self._link(row)}">Book now →</a>')

    # -- auto-reserve ------------------------------------------------------ #

    def reserver(self):
        if self._reserver is None:
            import cp_reserve  # only needed when booking

            self._reserver = cp_reserve.Reserver(self.cp.fe, self.cfg, cp=self.cp)
        return self._reserver

    def _try_reserve(self, row: dict, st: dict) -> None:
        errors = st.get("errors", 0)
        if errors >= MAX_RESERVE_ERRORS:
            return
        log(f"auto-reserve: {row['key']} …")
        res = self.reserver().reserve(row["trip"], row["date"])
        log(f"auto-reserve: {res.status} — {res.message}")
        link = f'<a href="{self._link(row)}">Booking page →</a>'

        if res.status == "confirmed":
            st["reserved"] = True
            st["reference"] = res.reference
            self.state["reserved_days"][row["date"].isoformat()] = row["key"]
            self.state.pop("auth_alerted", None)
            self._send(f"✅ <b>Seat reserved</b>\n{self._trip_line(row)}\n"
                       f"{html.escape(res.seat or 'seat not shown')} · "
                       f"ref {html.escape(res.reference or '?')}\n\n"
                       "It's in myCP → My trips.")
            return

        if res.status == "already_booked":
            # You hold a reservation on this train already (booked elsewhere).
            st["reserved"] = True
            st["reference"] = "booked elsewhere"
            self.state["reserved_days"][row["date"].isoformat()] = row["key"]
            self._send(f"ℹ️ <b>You already have this train</b>\n{self._trip_line(row)}\n"
                       f"CP said: {html.escape(res.message[:200])}\n"
                       "Not trying again for this day.", silent=True)
            return

        if res.status == "no_seat":
            # The search says bookable but CP wouldn't build a cart: the train
            # is full. Keep trying every poll; tell the user once.
            self.state.pop("auth_alerted", None)
            if not st.get("full_noted"):
                st["full_noted"] = True
                self._send(f"⏳ <b>Train full — watching</b>\n{self._trip_line(row)}\n"
                           f"CP said: {html.escape(res.message[:200])}\n"
                           "I'll book the moment a seat frees up.", silent=True)
            return

        if res.status == "auth":
            if not self.state.get("auth_alerted"):
                self.state["auth_alerted"] = datetime.now().isoformat(timespec="seconds")
                self._send("🔑 <b>CP login expired — can't auto-reserve</b>\n"
                           f"{self._trip_line(row)}\n\n"
                           "CP ends logins after 30 minutes. Run "
                           "<code>python3 cp_reserve.py --login</code> on the "
                           "watcher machine (add <code>--remember</code> to let it "
                           "log in again by itself). Book by hand meanwhile: "
                           f"{link}")
            return

        # not_free / error: something real went wrong — limited retries
        st["errors"] = errors + 1
        last = st["errors"] >= MAX_RESERVE_ERRORS
        self._send(f"⚠️ <b>Auto-reserve failed</b> ({st['errors']}/{MAX_RESERVE_ERRORS})\n"
                   f"{self._trip_line(row)}\n"
                   f"<pre>{html.escape(res.message[-600:])}</pre>\n"
                   + ("Giving up on this train — book by hand: " if last
                      else "Will retry next poll. Or book by hand: ") + link)

    def keepalive(self) -> None:
        if self.auto_reserve:
            try:
                self.reserver().auth.keepalive()
            except Exception as e:  # noqa: BLE001
                log(f"session keepalive failed: {e}")

    # -- loop -------------------------------------------------------------- #

    def run(self) -> None:
        interval = max(20, int(self.poll.get("interval_seconds", 60)))
        jitter = max(0, int(self.poll.get("jitter_seconds", 15)))
        hours = self.poll.get("active_hours") or ["00:00", "23:59"]

        self.describe(announce=True)
        while True:
            if not in_window(datetime.now().strftime("%H:%M"), hours):
                self.keepalive()
                time.sleep(300)
                continue
            try:
                hits = self.check()
                log(f"{len(hits)} bookable now" if hits else "no seats in window")
            except KeyboardInterrupt:
                raise
            except Exception as e:  # noqa: BLE001
                log(f"poll failed: {e!r}; backing off")
                time.sleep(120)
                continue
            self.keepalive()
            time.sleep(interval + random.uniform(0, jitter))

    def describe(self, announce: bool = False) -> None:
        days = self.dates()
        span = f"{days[0]}..{days[-1]}" if days else "no dates left in range"
        log(f"watching {self.origin_name} ({self.origin}) → "
            f"{self.dest_name} ({self.dest})")
        log(
            f"{span} · {self.window[0]}–{self.window[1]} · "
            f"class {self.cls} · {self.pax} pax · "
            f"services {sorted(self.services) or 'any'}"
            + (f" · train {sorted(self.train_filter)}" if self.train_filter else "")
            + (f" · {'/'.join(sorted(self.weekdays))}" if self.weekdays else "")
            + (" · Green Rail Pass (24h reservations)" if self.green else "")
            + (" · AUTO-RESERVE" if self.auto_reserve else "")
        )
        if announce and self.tg.get("bot_token") and self.tg.get("chat_id"):
            telegram(
                self.tg["bot_token"],
                self.tg["chat_id"],
                f"👀 Watching {self.origin_name} → {self.dest_name}\n"
                f"{span}, {self.window[0]}–{self.window[1]}"
                + (" · auto-reserve on" if self.auto_reserve else ""),
                silent=True,
            )


# --------------------------------------------------------------------------- #
# cli
# --------------------------------------------------------------------------- #

def load_config(path: Path) -> dict:
    if not path.exists():
        raise SystemExit(
            f"No config at {path}. Copy config.example.json to config.json first."
        )
    return json.loads(path.read_text())


def print_table(w: Watcher) -> None:
    rows = w.scan()
    now = datetime.now()
    by_day: dict[date, list[dict]] = {}
    for r in rows:
        by_day.setdefault(r["date"], []).append(r)
    bookable = 0
    for day, items in by_day.items():
        print(f"\n{day}  ({len(items)} trains in window)")
        for r in items:
            t = r["trip"]
            reg, promo = price_of(t, w.cls)
            if r["opens"] and r["opens"] > now:
                mark, note = "⏳", f"  pass window opens {r['opens']:%d %b %H:%M}"
            elif r["available"]:
                mark, note = "✅", ""
                bookable += 1
            else:
                mark, note = "✗ ", ""
            st = w.state["alerts"].get(r["key"], {})
            if st.get("reserved"):
                note += f"  reserved ({st.get('reference', '')})"
            print(f"  {mark} {t['departureTime']}→{t['arrivalTime']} "
                  f"{r['service']:3} {train_number(t):>5} "
                  f"{money(promo if promo is not None else reg)}{note}")
    if not rows:
        print("\nNo matching trains in the date range.")
    print(f"\n{bookable} bookable trip(s) right now (per the public search).")


def main() -> None:
    ap = argparse.ArgumentParser(description="Watch cp.pt for seats on a full train")
    ap.add_argument("-c", "--config", default=str(BASE_DIR / "config.json"))
    ap.add_argument("--check", action="store_true", help="print availability table")
    ap.add_argument("--once", action="store_true", help="single poll, then exit")
    ap.add_argument("--test-telegram", action="store_true")
    ap.add_argument("--stations", metavar="QUERY", help="search station names")
    args = ap.parse_args()

    cfg = load_config(Path(args.config))

    if args.stations:
        cp = CP(cfg.get("language", "en"))
        q = norm(args.stations)
        for s in cp.stations():
            if q in norm(s["designation"]):
                print(f"{s['code']:>12}  {s['designation']}")
        return

    if args.test_telegram:
        tg = cfg.get("telegram", {})
        ok = telegram(tg.get("bot_token", ""), tg.get("chat_id", ""),
                      "✅ cp-seat-watch is connected.")
        print("sent" if ok else "failed — check bot_token / chat_id")
        sys.exit(0 if ok else 1)

    w = Watcher(cfg)

    if args.check:
        w.describe()
        print_table(w)
        return

    if args.once:
        hits = w.check()
        print(f"{len(hits)} bookable trip(s).")
        return

    try:
        w.run()
    except KeyboardInterrupt:
        log("stopped")


if __name__ == "__main__":
    main()
