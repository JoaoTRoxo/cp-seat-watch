#!/usr/bin/env python3
"""
cp_reserve.py — authenticated reservation helper for cp.pt.

CP has no password grant on their login server, so this drives the same
authorization-code + PKCE flow the website uses, then talks to the ticketing API
with the resulting token. The cart → pass → client → confirm sequence mirrors
what the website's checkout does for a €0 (Green Rail Pass) sale.

Commands:
    python3 cp_reserve.py --login        # log in, store tokens in session.json
    python3 cp_reserve.py --whoami       # show what CP knows about your account
    python3 cp_reserve.py --probe        # build the cart, apply the pass, report
                                         # the total, then cancel it (no booking)
    python3 cp_reserve.py --reserve      # same, and confirm if the total is €0

    --date YYYY-MM-DD, --departure HH:MM, --train N pick the train; by default
    it's the next departure that matches config.json.

Exit codes: 0 booked / probe ok, 2 train full, 3 not logged in,
4 you already hold a reservation on that train, 1 anything else.

cp_watch.py imports this module (Reserver) when "auto_reserve" is on.
"""

from __future__ import annotations

import argparse
import base64
import getpass
import hashlib
import http.cookiejar
import json
import os
import re
import secrets
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from datetime import date, datetime, timedelta
from pathlib import Path

from cp_watch import BASE_DIR, CP, UA, Watcher, departure_dt, fe_config, log, \
    service_of, train_number

SESSION = BASE_DIR / "session.json"
# Optional saved login (`--login --remember`). CP ends every session 30 minutes
# after sign-in, refresh or not, so unattended runs must log in again.
CREDENTIALS = (Path(os.environ.get("XDG_CONFIG_HOME") or Path.home() / ".config")
               / "cp-seat-watch" / "credentials.json")

ISSUER = "https://login.cp.pt/realms/cpclients"
AUTH_URL = f"{ISSUER}/protocol/openid-connect/auth"
TOKEN_URL = f"{ISSUER}/protocol/openid-connect/token"
USERINFO_URL = f"{ISSUER}/protocol/openid-connect/userinfo"
CLIENT_ID = "websitecp"
REDIRECT_URI = "https://www.cp.pt/cmd/callback"


# --------------------------------------------------------------------------- #
# helpers
# --------------------------------------------------------------------------- #

def b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).decode().rstrip("=")


class LoginError(RuntimeError):
    pass


class APIError(RuntimeError):
    def __init__(self, msg: str, code: int = 0, body: str = ""):
        super().__init__(msg)
        self.code = code
        self.body = body


def opener() -> urllib.request.OpenerDirector:
    jar = http.cookiejar.CookieJar()
    op = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))
    op.addheaders = [("User-Agent", UA), ("Accept-Language", "en-GB,en;q=0.9")]
    return op


def api_message(body: str) -> str:
    """Pull the human-readable part out of a CP error body."""
    try:
        d = json.loads(body)
    except Exception:  # noqa: BLE001
        return body.strip()[:300]
    if isinstance(d, dict):
        msgs = d.get("messages") or d.get("errors") or []
        parts = [m.get("description") or m.get("message") or str(m)
                 for m in msgs if isinstance(m, dict)]
        parts += [str(d[k]) for k in ("description", "message", "error_description",
                                      "error") if d.get(k)]
        if parts:
            return "; ".join(dict.fromkeys(parts))[:300]
    return json.dumps(d, ensure_ascii=False)[:300]


# --------------------------------------------------------------------------- #
# auth
# --------------------------------------------------------------------------- #

class Auth:
    """Keycloak tokens persisted in session.json (mode 600; no password)."""

    def __init__(self, path: Path = SESSION):
        self.path = path
        self.tokens: dict = {}
        self._mtime = 0.0

    # -- session persistence ------------------------------------------------ #

    def load(self) -> bool:
        try:
            self.tokens = json.loads(self.path.read_text())
            self._mtime = self.path.stat().st_mtime
        except Exception:  # noqa: BLE001
            return False
        return bool(self.tokens.get("refresh_token"))

    def _reload_if_changed(self) -> None:
        """Pick up a `--login` run from another process (the watcher keeps going)."""
        try:
            m = self.path.stat().st_mtime
        except OSError:
            return
        if m != self._mtime:
            self.load()

    def save(self) -> None:
        tmp = self.path.with_suffix(".tmp")
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as f:
            json.dump(self.tokens, f, indent=2)
        tmp.replace(self.path)
        self._mtime = self.path.stat().st_mtime

    # -- login -------------------------------------------------------------- #

    def login(self, username: str, password: str) -> dict:
        verifier = b64url(secrets.token_bytes(64))
        challenge = b64url(hashlib.sha256(verifier.encode()).digest())
        state = b64url(secrets.token_bytes(16))

        params = {
            "client_id": CLIENT_ID,
            "redirect_uri": REDIRECT_URI,
            "response_type": "code",
            "scope": "openid profile email",
            "state": state,
            "code_challenge": challenge,
            "code_challenge_method": "S256",
        }
        op = opener()
        html = op.open(AUTH_URL + "?" + urllib.parse.urlencode(params),
                       timeout=30).read().decode()

        m = re.search(r'<form id="kc-form-login"[^>]*action="([^"]+)"', html)
        if not m:
            if "kc-form-login" not in html:
                raise LoginError("unexpected login page (no form) — layout changed?")
            raise LoginError("could not find the login form action")
        action = m.group(1).replace("&amp;", "&")

        body = urllib.parse.urlencode(
            {"username": username, "password": password, "credentialId": ""}
        ).encode()
        try:
            resp = op.open(urllib.request.Request(action, data=body), timeout=30)
            page = resp.read().decode()
        except urllib.error.HTTPError as e:
            resp = e
            page = e.read().decode()

        if "kc-form-login" in page:
            err = re.search(r'kc-feedback-text[^>]*>\s*([^<\n]+)', page)
            raise LoginError((err.group(1).strip() if err else "login rejected"))

        # optional consent screen
        if "kc-consent" in page or "kc-form-consent" in page:
            cm = re.search(r'<form[^>]*action="([^"]+)"', page)
            if cm:
                data = urllib.parse.urlencode({"accept": "Yes"}).encode()
                resp = op.open(urllib.request.Request(
                    cm.group(1).replace("&amp;", "&"), data=data), timeout=30)
                page = resp.read().decode()

        final = resp.geturl()
        q = urllib.parse.parse_qs(urllib.parse.urlparse(final).query)
        if "code" not in q:
            found = re.search(r'[?&]code=([^&"\']+)', page)
            if not found:
                raise LoginError(f"no authorization code in redirect: {final[:120]}")
            code = urllib.parse.unquote(found.group(1))
        else:
            code = q["code"][0]

        data = urllib.parse.urlencode({
            "grant_type": "authorization_code",
            "client_id": CLIENT_ID,
            "code": code,
            "redirect_uri": REDIRECT_URI,
            "code_verifier": verifier,
        }).encode()
        t = json.loads(op.open(urllib.request.Request(TOKEN_URL, data=data),
                               timeout=30).read().decode())
        t["obtained_at"] = int(time.time())
        self.tokens = t
        self.save()
        return t

    def relogin(self) -> bool:
        """Log in again from CP_USER/CP_PASS or the --remember file."""
        creds = saved_credentials()
        if not creds:
            return False
        try:
            self.login(*creds)
            log("session ended; logged in again with the saved credentials")
            return True
        except Exception as e:  # noqa: BLE001
            log(f"re-login with the saved credentials failed: {e}")
            return False

    def refresh(self) -> bool:
        if not self.tokens.get("refresh_token"):
            return False
        data = urllib.parse.urlencode({
            "grant_type": "refresh_token",
            "client_id": CLIENT_ID,
            "refresh_token": self.tokens["refresh_token"],
        }).encode()
        try:
            t = json.loads(opener().open(
                urllib.request.Request(TOKEN_URL, data=data), timeout=30).read().decode())
        except urllib.error.HTTPError as e:
            with e:
                log(f"token refresh refused ({e.code}): {api_message(e.read().decode())}")
            return False
        except Exception as e:  # noqa: BLE001
            log(f"token refresh failed: {e}")
            return False
        t["obtained_at"] = int(time.time())
        if "refresh_token" not in t:
            t["refresh_token"] = self.tokens["refresh_token"]
        self.tokens = t
        self.save()
        return True

    def _age(self) -> int:
        return int(time.time()) - int(self.tokens.get("obtained_at", 0))

    def access_token(self) -> str:
        self._reload_if_changed()
        if not self.tokens.get("access_token"):
            if not self.relogin():
                raise LoginError("not logged in — run `python3 cp_reserve.py --login`")
        if self._age() > int(self.tokens.get("expires_in", 300)) - 30:
            if not (self.refresh() or self.relogin()):
                raise LoginError("session expired — run `python3 cp_reserve.py --login`")
        return self.tokens["access_token"]

    def keepalive(self) -> bool:
        """Refresh before Keycloak's idle timeout, and log in again (if
        credentials are saved) once CP's 30-minute session cap ends it."""
        self._reload_if_changed()
        if not self.tokens.get("refresh_token"):
            return False
        idle = int(self.tokens.get("refresh_expires_in") or 0)
        if idle == 0:  # offline token: nothing to keep alive
            return True
        if self._age() < idle / 2:
            return True
        if self._age() >= idle - 30:  # already dead
            return self.relogin()
        return self.refresh()

    def claims(self) -> dict:
        req = urllib.request.Request(
            USERINFO_URL, headers={"Authorization": f"Bearer {self.access_token()}"})
        try:
            return json.loads(opener().open(req, timeout=30).read().decode())
        except urllib.error.HTTPError as e:
            e.close()
            if e.code in (401, 403):
                raise LoginError(f"CP rejected the session ({e.code})") from None
            raise


# --------------------------------------------------------------------------- #
# ticketing API
# --------------------------------------------------------------------------- #

class Ticketing:
    def __init__(self, fe: dict, auth: Auth):
        self.fe = fe
        self.auth = auth
        self.base = fe["ticketingApiUrl"].rstrip("/")

    def _headers(self, client_id: str | None = None) -> dict:
        h = {
            "X-Api-Key": self.fe["ticketingApiKey"],
            "x-cp-connect-id": self.fe["xcck"],
            "x-cp-connect-secret": self.fe["xccs"],
            "x-access-token": self.auth.access_token(),
            "Accept": "application/json",
            "Content-Type": "application/json",
            "User-Agent": UA,
            "Referer": "https://www.cp.pt/",
        }
        if client_id:
            h["x-cp-client-id"] = client_id
        return h

    def call(self, method: str, path: str, body: dict | None = None,
             client_id: str | None = None):
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(self.base + path, data=data, method=method,
                                     headers=self._headers(client_id))
        try:
            with urllib.request.urlopen(req, timeout=60) as r:
                raw = r.read().decode()
        except urllib.error.HTTPError as e:
            with e:
                text = e.read().decode(errors="replace")
            raise APIError(f"{method} {path} → {e.code}: {api_message(text)}",
                           e.code, text) from None
        return json.loads(raw) if raw else {}


def sale_body(trip: dict, day: str, quantity: int = 1, cls: int = 2) -> dict:
    secs = [{
        "trainNumber": s["trainNumber"],
        "departureStation": {"code": s["departureStation"]["code"]},
        "arrivalStation": {"code": s["arrivalStation"]["code"]},
        "serviceCode": {"code": s["serviceCode"]["code"],
                        "designation": s["serviceCode"]["designation"]},
    } for s in trip["travelSections"]]
    return {
        "quantity": quantity,
        "travelClass": {"code": str(cls)},
        "travelDate": day,
        "outwardTrip": secs,
        "seatOptions": None,
        "lang": "EN",
    }


# The Green Rail Pass discount is item 302 ("Passe Ferrov. Verde") in SIV. It is
# only offered for departures less than 24 h away, and it needs the number
# printed on the CP card as inputData. Verified with --probe on 2026-11-10: the
# cart drops to €0,00 once it's applied.
PASS_CODES = {"302"}
PASS_HINTS = ("rail green pass", "green rail pass", "passe ferroviario verde",
              "passe ferroviário verde", "passe ferrov. verde")


# Both seen from POST /sale (HTTP 500) on a full IC on 2026-11-15.
NO_SEATS = re.compile(r"not enough seats|no seats available|WS:RES:11[46]"
                      r"|sem lugares|lugares (suficientes|dispon)", re.IGNORECASE)


# Applying the pass when you already hold a reservation on that train
# (HTTP 500 from PUT /sale/{id}/items, seen 2026-11-15). Final for that day.
ALREADY_BOOKED = re.compile(r"already booked this train|SIV:BSC:5151", re.IGNORECASE)


def amount(value: str | None) -> float | None:
    if not value:
        return None
    cleaned = (value.replace("€", "").replace(" ", "").replace(" ", "")
               .replace(".", "").replace(",", ".").strip())
    try:
        return float(cleaned)
    except ValueError:
        return None


def seats_of(sale: dict) -> list[str]:
    out = []
    for s in (sale.get("travelData") or {}).get("outwardTrip") or []:
        for sd in s.get("seatData") or []:
            out.append(f"carriage {sd.get('carriageNumber')} seat {sd.get('seatNumber')}")
    return out


def summarise(sale: dict) -> None:
    print(f"  saleID      {sale.get('saleID')}  ref {sale.get('reference')}")
    print(f"  total       {sale.get('totalAmount')}   balance {sale.get('balance')}")
    print(f"  status      {(sale.get('status') or {}).get('code')}")
    td = sale.get("travelData") or {}
    for t in td.get("ticketData") or []:
        info = t.get("itemData") or {}
        print(f"  ticket      {(t.get('code') or {}).get('designation')} "
              f"amount={info.get('amount')}")
        for it in t.get("items") or []:
            print(f"    + {it.get('itemType')} {(it.get('code') or {}).get('designation')}"
                  f" {(it.get('itemData') or {}).get('amount')}")
    for seat in seats_of(sale):
        print(f"  seat        {seat}")
    for m in sale.get("messages") or []:
        print(f"  message     {m}")


# --------------------------------------------------------------------------- #
# the reservation itself
# --------------------------------------------------------------------------- #

@dataclass
class Result:
    # confirmed | dry_run | no_seat | not_free | already_booked | auth | error
    status: str
    message: str
    reference: str = ""
    seat: str = ""
    sale: dict | None = None


class Reserver:
    def __init__(self, fe: dict, cfg: dict, cp: CP | None = None,
                 auth: Auth | None = None, verbose: bool = False):
        self.fe = fe
        self.cfg = cfg
        self.cp = cp or CP(cfg.get("language", "en"), fe)
        self.auth = auth or Auth()
        if auth is None:
            self.auth.load()
        self.tk = Ticketing(fe, self.auth)
        self.verbose = verbose
        self._account: dict | None = None

    def account(self) -> dict:
        if self._account is None:
            self._account = self.auth.claims() or {}
        return self._account

    def _say(self, msg: str) -> None:
        if self.verbose:
            print(msg, flush=True)

    def _find_pass_item(self, sale_id, client_id) -> dict | None:
        items = self.tk.call("GET", f"/sale/{sale_id}/items/available", None, client_id)
        lst = items if isinstance(items, list) else (items.get("items") or [])
        for it in lst:
            code = str(it.get("code") or "")
            dsg = (it.get("designation") or "").lower()
            if code in PASS_CODES or any(h in dsg for h in PASS_HINTS):
                return it
        return None

    def _cancel(self, sale_id, client_id) -> str:
        try:
            self.tk.call("DELETE", f"/sale/{sale_id}", None, client_id)
            return "cart cancelled, seat released"
        except Exception as e:  # noqa: BLE001
            return f"could not cancel cart {sale_id} ({e}); it expires on its own"

    def reserve(self, trip: dict, day: date | str, confirm: bool = True) -> Result:
        day = day.isoformat() if isinstance(day, date) else day
        j = self.cfg["journey"]
        pax_n = int(j.get("passengers", 1))
        cls = int(j.get("travel_class", 2))
        passenger = self.cfg.get("passenger") or {}
        card = str(self.cfg.get("cp_card") or "").strip()

        # 1. who are we
        try:
            acct = self.account()
        except LoginError as e:
            return Result("auth", str(e))
        except Exception as e:  # noqa: BLE001
            return Result("error", f"could not read the CP account: {e}")
        client_id = acct.get("email") or acct.get("preferred_username")

        # 2. cart — this is where CP allocates the seat, or refuses
        try:
            sale = self.tk.call("POST", "/sale",
                                sale_body(trip, day, pax_n, cls), client_id)
        except LoginError as e:
            return Result("auth", str(e))
        except APIError as e:
            if e.code in (401, 403):
                self._account = None
                return Result("auth", str(e))
            # CP answers a full train with HTTP 500 "There are not enough seats
            # available for the complete request" (WS:RES:116), seen 2026-11-15.
            if NO_SEATS.search(e.body or "") or (e.code < 500 and e.code != 429):
                return Result("no_seat", api_message(e.body) or str(e))
            return Result("error", str(e))
        except Exception as e:  # noqa: BLE001
            return Result("error", f"POST /sale failed: {e}")

        sale_id = sale.get("saleID")
        if sale_id is None:
            return Result("no_seat", api_message(json.dumps(sale)) or "no cart created",
                          sale=sale)
        client_id = (sale.get("clientData") or {}).get("clientID") or client_id
        self._say(f"Cart {sale_id} created.")
        if self.verbose:
            summarise(sale)

        def bail(status: str, msg: str) -> Result:
            return Result(status, f"{msg} — {self._cancel(sale_id, client_id)}",
                          sale=sale)

        try:
            # 3. traveller, like the site does before items
            if passenger.get("name") and passenger.get("id_number"):
                self.tk.call("PUT", f"/sale/{sale_id}/passengers", {"salePassengers": [{
                    "idtype": {"code": passenger.get("id_type", "CC"),
                               "designation": passenger.get("id_designation",
                                                            "Cartão de Cidadão")},
                    "passengerID": str(passenger["id_number"]),
                    "passengerName": passenger["name"],
                } for _ in range(pax_n)]}, client_id)

            # 4. the pass
            if amount(sale.get("totalAmount")) != 0.0:
                if not card:
                    return bail("not_free", "no CP card number configured (`cp_card`)")
                item = self._find_pass_item(sale_id, client_id)
                if not item:
                    return bail("not_free", "CP did not offer the Green Rail Pass on "
                                f"this train (total {sale.get('totalAmount')})")
                self._say(f"Applying Green Rail Pass (item {item.get('code')}) …")
                sale = self.tk.call("PUT", f"/sale/{sale_id}/items", {"requestedItems": [{
                    "itemCode": str(item.get("code")),
                    "relatedTrain": None,
                    "ticketIndex": i,
                    "type": "DISCOUNT",
                    "inputData": card,
                } for i in range(pax_n)]}, client_id) or sale
                if self.verbose:
                    summarise(sale)
                if amount(sale.get("totalAmount")) != 0.0:
                    return bail("not_free", "pass refused — total is still "
                                f"{sale.get('totalAmount')}")

            seat = ", ".join(seats_of(sale))
            if not seat:
                log("warning: CP allocated no seat number on this cart")
            if not confirm:
                return bail("dry_run", f"total €0, {seat or 'no seat number'}; "
                            "not confirmed")

            # 5. buyer details, then confirm — the site's €0 checkout path
            try:
                self.tk.call("PUT", f"/sale/{sale_id}/client", {
                    "clientEmail": acct.get("email") or client_id,
                    "clientID": client_id,
                    "clientMobile": str(passenger.get("mobile") or ""),
                    "clientName": passenger.get("name") or acct.get("name") or "",
                }, client_id)
            except APIError as e:
                log(f"setting buyer details failed ({e}); confirming anyway")
            out = self.tk.call("PUT", f"/sale/{sale_id}/confirm", None, client_id)
        except LoginError as e:
            return bail("auth", str(e))
        except APIError as e:
            if ALREADY_BOOKED.search(e.body or ""):
                return bail("already_booked", api_message(e.body))
            return bail("error", str(e))
        except Exception as e:  # noqa: BLE001
            return bail("error", str(e))

        (BASE_DIR / "confirmed.json").write_text(json.dumps(out, indent=2))
        ref = (out or {}).get("reference") or sale.get("reference") or ""
        return Result("confirmed", f"reserved {seat or 'seat'} (ref {ref})",
                      reference=ref, seat=seat or (", ".join(seats_of(out or {}))),
                      sale=out)


# --------------------------------------------------------------------------- #
# cli
# --------------------------------------------------------------------------- #

def saved_credentials() -> tuple[str, str] | None:
    user, pw = os.environ.get("CP_USER"), os.environ.get("CP_PASS")
    if user and pw:
        return user, pw
    try:
        d = json.loads(CREDENTIALS.read_text())
    except Exception:  # noqa: BLE001
        return None
    if d.get("user") and d.get("password"):
        return d["user"], d["password"]
    return None


def cmd_login(remember: bool = False) -> None:
    print("CP login (same credentials as cp.pt / myCP)")
    if remember:
        print(f"  --remember: after a successful login your password is saved in "
              f"plain text to\n  {CREDENTIALS} (only your user can read it), so "
              "the watcher can\n  log in again every 30 minutes. Ctrl-C to cancel.")
    user = os.environ.get("CP_USER") or input("  email or CP card number: ").strip()
    pw = os.environ.get("CP_PASS") or getpass.getpass("  password: ")
    try:
        t = Auth().login(user, pw)
    except LoginError as e:
        raise SystemExit(f"login failed: {e}")
    print(f"  ok — logged in; CP ends this session after 30 minutes "
          f"(refresh window now {t.get('refresh_expires_in', '?')}s)")
    if remember:
        CREDENTIALS.parent.mkdir(parents=True, exist_ok=True)
        os.chmod(CREDENTIALS.parent, 0o700)
        fd = os.open(CREDENTIALS, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as f:
            json.dump({"user": user, "password": pw}, f)
        os.chmod(CREDENTIALS, 0o600)
        print(f"  saved — the watcher will log in again on its own. "
              f"Remove with: python3 cp_reserve.py --forget")
    elif not saved_credentials():
        print("  note: nothing saved, so unattended runs stop when the session "
              "ends.\n  Use --login --remember to let it log in again by itself.")


def pick_trip(r: Reserver, args) -> tuple[date, dict]:
    """The train to book: --date/--departure/--train, else the next departure
    that matches the watcher's filters."""
    w = Watcher(r.cfg, cp=r.cp)
    days = [date.fromisoformat(args.date)] if args.date else \
        [date.today(), date.today() + timedelta(days=1)]
    now = datetime.now()
    for day in days:
        for trip in r.cp.search(w.origin, w.dest, day, w.cls, w.pax):
            dep = trip.get("departureTime") or ""
            if args.departure and dep != args.departure:
                continue
            if args.train and train_number(trip) != str(args.train):
                continue
            if not (args.departure or args.train) and not w.matches(trip):
                continue
            if departure_dt(day, dep) <= now:
                continue
            return day, trip
    raise SystemExit("No matching train found (check --date/--departure/--train "
                     "and the filters in config.json).")


def main() -> None:
    ap = argparse.ArgumentParser(description="Reserve a CP train (Green Rail Pass)")
    ap.add_argument("-c", "--config", default=str(BASE_DIR / "config.json"))
    ap.add_argument("--login", action="store_true")
    ap.add_argument("--remember", action="store_true",
                    help="with --login: save the password so it can log in again")
    ap.add_argument("--forget", action="store_true",
                    help="delete the saved password")
    ap.add_argument("--whoami", action="store_true")
    ap.add_argument("--probe", action="store_true",
                    help="build the cart and apply the pass, then cancel it")
    ap.add_argument("--reserve", action="store_true",
                    help="build the cart and confirm it if it costs €0")
    ap.add_argument("--date", help="YYYY-MM-DD")
    ap.add_argument("--departure", help="HH:MM of the train")
    ap.add_argument("--train", help="train number, e.g. 523")
    args = ap.parse_args()

    if args.login:
        cmd_login(args.remember)
        return
    if args.forget:
        CREDENTIALS.unlink(missing_ok=True)
        print(f"removed {CREDENTIALS}")
        return

    cfg = json.loads(Path(args.config).read_text())
    fe = fe_config()
    r = Reserver(fe, cfg, verbose=True)
    if not r.auth.tokens:
        raise SystemExit("not logged in — run: python3 cp_reserve.py --login")

    if args.whoami:
        try:
            print(json.dumps(r.account(), indent=2, ensure_ascii=False))
        except LoginError as e:
            raise SystemExit(str(e))
        return

    if not (args.probe or args.reserve):
        ap.print_help()
        return

    day, trip = pick_trip(r, args)
    print(f"{cfg['journey']['origin']} → {cfg['journey']['destination']} · {day} "
          f"{trip['departureTime']} {service_of(trip)} {train_number(trip)}")
    res = r.reserve(trip, day, confirm=args.reserve)
    if res.sale:
        (BASE_DIR / "probe.json").write_text(json.dumps(res.sale, indent=2))
    print(f"\n{res.status.upper()}: {res.message}")
    if res.status == "confirmed":
        print("Reservation is in myCP → My trips.")
    sys.exit({"confirmed": 0, "dry_run": 0, "no_seat": 2, "auth": 3,
              "already_booked": 4}.get(res.status, 1))


if __name__ == "__main__":
    main()
