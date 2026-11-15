"""
End-to-end tests against a fake CP: a local HTTP server stands in for the
Keycloak token/userinfo endpoints and the ticketing API, and a fake search
returns one train. Nothing here talks to cp.pt.

    python3 -m unittest discover -s tests -v
"""

from __future__ import annotations

import json
import sys
import tempfile
import threading
import time
import unittest
from datetime import datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

import cp_reserve  # noqa: E402
import cp_watch  # noqa: E402


# --------------------------------------------------------------------------- #
# fake CP server
# --------------------------------------------------------------------------- #

class FakeCP:
    def __init__(self):
        self.calls: list[tuple[str, str, dict | None]] = []
        self.mode_sale = "ok"        # ok | full | error500
        self.offer_pass = True
        self.already_booked = False
        self.pass_works = True
        self.refresh_ok = True
        self.userinfo_ok = True
        self.next_id = 1000

    def sale(self, sale_id: int, total: str) -> dict:
        return {
            "saleID": sale_id,
            "reference": f"CP-FAKE{sale_id}",
            "totalAmount": total,
            "balance": total,
            "status": {"code": "PENDING"},
            "clientData": {"clientID": "me@example.com"},
            "messages": [],
            "travelData": {"outwardTrip": [{"seatData": [
                {"trainNumber": 523, "carriageNumber": 21, "seatNumber": 67}]}],
                "ticketData": []},
        }

    def handle(self, method: str, path: str, body: dict | None):
        self.calls.append((method, path, body))
        if path == "/token":
            if not self.refresh_ok:
                return 400, {"error": "invalid_grant",
                             "error_description": "Session not active"}
            return 200, {"access_token": "AT2", "refresh_token": "RT2",
                         "expires_in": 300, "refresh_expires_in": 1800}
        if path == "/userinfo":
            if not self.userinfo_ok:
                return 401, {"error": "invalid_token"}
            return 200, {"email": "me@example.com", "name": "Me"}
        if method == "POST" and path == "/sale":
            if self.mode_sale == "full":  # what CP really sends (2026-11-15)
                return 500, {"messages": [{
                    "code": "WS:RES:9XX|116",
                    "description": "Attention\nThere are not enough seats available "
                                   "for the complete request\nWS:RES:9XX|116"}],
                    "message": "Reservation system error; WS:RES:116"}
            if self.mode_sale == "full_class":  # CP's other wording, same day
                return 500, {"message": "There are no seats available in the "
                                        "class you selected"}
            if self.mode_sale == "full400":
                return 400, {"messages": [{"code": "E123",
                                           "description": "Sem lugares disponíveis"}]}
            if self.mode_sale == "error500":
                return 500, {"message": "internal"}
            self.next_id += 1
            return 200, self.sale(self.next_id, "€ 22,20")
        parts = path.strip("/").split("/")
        if parts[0] == "sale" and len(parts) >= 2:
            sid = int(parts[1])
            tail = "/".join(parts[2:])
            if method == "DELETE" and not tail:
                return 200, {}
            if method == "GET" and tail == "items/available":
                return 200, ([{"code": "302", "designation": "Passe Ferrov. Verde"}]
                             if self.offer_pass else [])
            if method == "PUT" and tail == "items" and self.already_booked:
                return 500, {"message": "You have already booked this train on "
                                        "the selected date\nSIV:BSC:5151"}
            if method == "PUT" and tail == "items":
                return 200, self.sale(sid, "€ 0,00" if self.pass_works else "€ 22,20")
            if method == "PUT" and tail in ("passengers", "client"):
                return 200, {}
            if method == "PUT" and tail == "confirm":
                return 200, {"saleID": sid, "reference": f"CP-FAKE{sid}",
                             "status": {"code": "CONFIRMED"}}
        return 404, {"message": f"no route {method} {path}"}

    def paths(self, method: str | None = None) -> list[str]:
        return [p for m, p, _ in self.calls if method is None or m == method]


def serve(fake: FakeCP) -> ThreadingHTTPServer:
    class H(BaseHTTPRequestHandler):
        def _go(self):
            n = int(self.headers.get("Content-Length") or 0)
            raw = self.rfile.read(n) if n else b""
            body = None
            if raw:
                try:
                    body = json.loads(raw)
                except ValueError:
                    body = {"form": raw.decode()}
            code, out = fake.handle(self.command, self.path, body)
            data = json.dumps(out).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        do_GET = do_POST = do_PUT = do_DELETE = _go

        def log_message(self, *a):  # quiet
            pass

    srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


# --------------------------------------------------------------------------- #
# fake public search
# --------------------------------------------------------------------------- #

def make_trip(dep: datetime, saleable: bool = True) -> dict:
    hhmm = f"{dep:%H:%M}"
    arr = f"{dep + timedelta(minutes=114):%H:%M}"
    return {
        "departureTime": hhmm, "arrivalTime": arr, "services": "IC",
        "saleableOnline": saleable,
        "travelSections": [{
            "trainNumber": 523,
            "serviceCode": {"code": "IC", "designation": "Intercidades"},
            "departureStation": {"code": "94-31039", "designation": "Lisboa Oriente"},
            "arrivalStation": {"code": "94-36004", "designation": "Coimbra-B"},
        }],
        "basePrices": [{"travelClass": 2, "priceType": 1, "centsValue": 2220}],
    }


class FakeSearch:
    def __init__(self, fe: dict, dep: datetime):
        self.fe = fe
        self.dep = dep
        self.saleable = True
        self.searches = 0

    def station_code(self, name: str) -> str:
        return {"Lisboa Oriente": "94-31039", "Coimbra-B": "94-36004"}[name]

    def search(self, origin, dest, day, cls, pax):
        self.searches += 1
        if day != self.dep.date():
            return []
        return [make_trip(self.dep, self.saleable)]


# --------------------------------------------------------------------------- #
# tests
# --------------------------------------------------------------------------- #

class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.fake = FakeCP()
        self.srv = serve(self.fake)
        url = f"http://127.0.0.1:{self.srv.server_port}"
        self._saved = (cp_reserve.TOKEN_URL, cp_reserve.USERINFO_URL,
                       cp_reserve.SESSION, cp_reserve.BASE_DIR,
                       cp_reserve.CREDENTIALS)
        cp_reserve.CREDENTIALS = self.tmp / "credentials.json"  # never the real one
        cp_reserve.TOKEN_URL = url + "/token"
        cp_reserve.USERINFO_URL = url + "/userinfo"
        cp_reserve.SESSION = self.tmp / "session.json"
        cp_reserve.BASE_DIR = self.tmp
        self.fe = {**cp_watch.FALLBACK_API, "ticketingApiUrl": url}
        self.write_session(age=0)
        self.dep = (datetime.now() + timedelta(hours=3)).replace(second=0,
                                                                 microsecond=0)
        self.search = FakeSearch(self.fe, self.dep)
        self.cfg = {
            "journey": {
                "origin": "Lisboa Oriente", "destination": "Coimbra-B",
                "dates": {"mode": "next_days", "days": 2},
                "time_window": ["00:00", "23:59"], "services": ["IC"],
                "train": ["523"], "green_pass": True,
                "travel_class": 2, "passengers": 1,
            },
            "auto_reserve": True,
            "cp_card": "1234567890",
            "passenger": {"name": "Test Person", "id_type": "CC",
                          "id_number": "00000000ZZ0"},
            "poll": {}, "telegram": {},
            "state_file": str(self.tmp / "state.json"),
        }
        self.sent: list[str] = []
        self.environ = {}
        for k in ("CP_USER", "CP_PASS"):
            self.environ[k] = cp_reserve.os.environ.pop(k, None)

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()
        (cp_reserve.TOKEN_URL, cp_reserve.USERINFO_URL,
         cp_reserve.SESSION, cp_reserve.BASE_DIR,
         cp_reserve.CREDENTIALS) = self._saved
        for k, v in self.environ.items():
            if v is not None:
                cp_reserve.os.environ[k] = v

    def write_session(self, age: int, refresh_left: int = 1800, at: str = "AT1"):
        path = self.tmp / "session.json"
        path.write_text(json.dumps({
            "access_token": at, "refresh_token": "RT1", "expires_in": 300,
            "refresh_expires_in": refresh_left,
            "obtained_at": int(time.time()) - age,
        }))

    def watcher(self) -> cp_watch.Watcher:
        w = cp_watch.Watcher(self.cfg, cp=self.search)
        w._reserver = cp_reserve.Reserver(self.fe, self.cfg, cp=self.search,
                                          auth=self.auth())
        w._send = lambda text, silent=False: self.sent.append(text)
        return w

    def auth(self) -> cp_reserve.Auth:
        a = cp_reserve.Auth(self.tmp / "session.json")
        a.load()
        return a


class ReserveFlow(Base):
    def test_books_free_seat_in_site_order(self):
        w = self.watcher()
        hits = w.check()
        self.assertEqual(len(hits), 1)
        sale_paths = [p for p in self.fake.paths() if p.startswith("/sale")]
        sid = sale_paths[1].split("/")[2]
        self.assertEqual(sale_paths, [
            "/sale", f"/sale/{sid}/passengers", f"/sale/{sid}/items/available",
            f"/sale/{sid}/items", f"/sale/{sid}/client", f"/sale/{sid}/confirm"])
        items = [b for m, p, b in self.fake.calls if p.endswith("/items") and m == "PUT"]
        self.assertEqual(items[0]["requestedItems"][0]["inputData"], "1234567890")
        self.assertIn("Seat reserved", self.sent[-1])
        self.assertIn("carriage 21 seat 67", self.sent[-1])

        st = json.loads((self.tmp / "state.json").read_text())
        key = next(iter(st["alerts"]))
        self.assertTrue(st["alerts"][key]["reserved"])
        self.assertIn(self.dep.date().isoformat(), st["reserved_days"])

        # next polls (and a restart) must not book again
        n = len(self.fake.paths("POST"))
        self.watcher().check()
        self.watcher().check()
        self.assertEqual(len(self.fake.paths("POST")), n)
        self.assertTrue((self.tmp / "confirmed.json").exists())

    def test_full_train_keeps_trying_without_giving_up(self):
        self.fake.mode_sale = "full"
        w = self.watcher()
        for _ in range(5):
            w.check()
        self.assertEqual(self.fake.paths("POST").count("/sale"), 5)
        self.assertEqual(len(self.sent), 1)  # one "train full — watching" note
        self.assertIn("not enough seats", self.sent[0])
        # a seat frees up
        self.fake.mode_sale = "ok"
        w.check()
        self.assertIn("Seat reserved", self.sent[-1])

    def test_pass_not_offered_cancels_cart_and_caps_retries(self):
        self.fake.offer_pass = False
        w = self.watcher()
        for _ in range(5):
            w.check()
        self.assertEqual(self.fake.paths("POST").count("/sale"),
                         cp_watch.MAX_RESERVE_ERRORS)
        self.assertEqual(len(self.fake.paths("DELETE")), cp_watch.MAX_RESERVE_ERRORS)
        self.assertIn("Giving up", self.sent[-1])
        self.assertNotIn("/confirm", " ".join(self.fake.paths()))

    def test_already_booked_elsewhere_stops_for_the_day(self):
        self.fake.already_booked = True
        w = self.watcher()
        for _ in range(4):
            w.check()
        self.assertEqual(self.fake.paths("POST").count("/sale"), 1)
        self.assertEqual(len(self.fake.paths("DELETE")), 1)  # seat handed back
        self.assertEqual(len(self.sent), 1)
        self.assertIn("already have this train", self.sent[0])
        self.assertNotIn("/confirm", " ".join(self.fake.paths()))

    def test_pass_refused_cancels(self):
        self.fake.pass_works = False
        res = cp_reserve.Reserver(self.fe, self.cfg, cp=self.search,
                                  auth=self.auth()).reserve(
            make_trip(self.dep), self.dep.date())
        self.assertEqual(res.status, "not_free")
        self.assertIn("cart cancelled", res.message)

    def test_probe_does_not_confirm(self):
        res = cp_reserve.Reserver(self.fe, self.cfg, cp=self.search,
                                  auth=self.auth()).reserve(
            make_trip(self.dep), self.dep.date(), confirm=False)
        self.assertEqual(res.status, "dry_run")
        self.assertFalse(any(p.endswith("/confirm") for p in self.fake.paths()))
        self.assertEqual(len(self.fake.paths("DELETE")), 1)

    def test_every_full_train_wording_is_no_seat(self):
        for mode in ("full", "full_class", "full400"):
            self.fake.mode_sale = mode
            res = cp_reserve.Reserver(self.fe, self.cfg, cp=self.search,
                                      auth=self.auth()).reserve(
                make_trip(self.dep), self.dep.date())
            self.assertEqual(res.status, "no_seat", mode)

    def test_server_error_is_an_error_not_a_full_train(self):
        self.fake.mode_sale = "error500"
        res = cp_reserve.Reserver(self.fe, self.cfg, cp=self.search,
                                  auth=self.auth()).reserve(
            make_trip(self.dep), self.dep.date())
        self.assertEqual(res.status, "error")


class Sessions(Base):
    def test_expired_access_token_is_refreshed(self):
        self.write_session(age=400)  # access token stale, refresh still alive
        w = self.watcher()
        w.check()
        self.assertIn("/token", self.fake.paths())
        self.assertIn("Seat reserved", self.sent[-1])
        saved = json.loads((self.tmp / "session.json").read_text())
        self.assertEqual(saved["access_token"], "AT2")
        self.assertEqual((self.tmp / "session.json").stat().st_mode & 0o777, 0o600)

    def test_dead_session_alerts_once_then_recovers_after_login(self):
        self.write_session(age=4000)
        self.fake.refresh_ok = False
        w = self.watcher()
        w.check()
        w.check()
        self.assertEqual(len(self.sent), 1)
        self.assertIn("login expired", self.sent[0])
        self.assertNotIn("/sale", self.fake.paths())
        # user runs --login in another shell: new session.json on disk
        time.sleep(0.01)
        self.write_session(age=0, at="AT-fresh")
        self.fake.refresh_ok = True
        w.check()
        self.assertIn("Seat reserved", self.sent[-1])

    def test_dead_session_relogs_from_env(self):
        self.write_session(age=4000)
        self.fake.refresh_ok = False
        called = []

        def fake_login(user, pw):
            called.append(user)
            a.tokens = {"access_token": "AT3", "refresh_token": "RT3",
                        "expires_in": 300, "refresh_expires_in": 1800,
                        "obtained_at": int(time.time())}
            a.save()
            return a.tokens

        a = self.auth()
        a.login = fake_login
        cp_reserve.os.environ["CP_USER"] = "me@example.com"
        cp_reserve.os.environ["CP_PASS"] = "x"
        try:
            self.assertEqual(a.access_token(), "AT3")
        finally:
            del cp_reserve.os.environ["CP_USER"], cp_reserve.os.environ["CP_PASS"]
        self.assertEqual(called, ["me@example.com"])

    def test_dead_session_relogs_from_saved_file(self):
        self.write_session(age=4000)
        self.fake.refresh_ok = False
        cp_reserve.CREDENTIALS.write_text(json.dumps(
            {"user": "me@example.com", "password": "x"}))
        a = self.auth()
        seen = []

        def fake_login(user, pw):
            seen.append((user, pw))
            a.tokens = {"access_token": "AT4", "refresh_token": "RT4",
                        "expires_in": 300, "refresh_expires_in": 1800,
                        "obtained_at": int(time.time())}
            a.save()
            return a.tokens

        a.login = fake_login
        self.assertEqual(a.access_token(), "AT4")
        self.assertEqual(seen, [("me@example.com", "x")])

    def test_keepalive_refreshes_before_idle_timeout(self):
        a = self.auth()
        self.assertTrue(a.keepalive())
        self.assertNotIn("/token", self.fake.paths())  # fresh: nothing to do
        self.write_session(age=1000)  # past half of the 1800 s idle limit
        a = self.auth()
        self.assertTrue(a.keepalive())
        self.assertIn("/token", self.fake.paths())


class Alerts(Base):
    def test_manual_mode_alerts_once_per_opening(self):
        self.cfg["auto_reserve"] = False
        w = self.watcher()
        w.check()
        w.check()
        self.assertEqual(len(self.sent), 1)
        self.assertIn("Seat available", self.sent[0])
        self.search.saleable = False
        w.check()
        self.search.saleable = True
        w.check()
        self.assertEqual(len(self.sent), 2)
        self.assertEqual(self.fake.paths(), [])  # never touches ticketing

    def test_green_pass_waits_for_24h_window(self):
        self.search.dep = self.dep = datetime.now().replace(
            second=0, microsecond=0) + timedelta(hours=30)
        self.cfg["journey"]["dates"] = {"mode": "next_days", "days": 3}
        w = self.watcher()
        self.assertEqual(w.check(), [])
        self.assertEqual(self.fake.paths(), [])

    def test_weekday_filter(self):
        today = datetime.now().date()
        self.cfg["journey"]["weekdays"] = [cp_watch.WEEKDAYS[today.weekday()]]
        self.cfg["journey"]["dates"] = {"mode": "next_days", "days": 7}
        w = cp_watch.Watcher(self.cfg, cp=self.search)
        self.assertEqual(w.dates(), [today])

    def test_past_range_is_empty_not_a_crash(self):
        self.cfg["journey"]["dates"] = {"mode": "range", "from": "2026-01-01",
                                        "to": "2026-01-02"}
        w = self.watcher()
        self.assertEqual(w.dates(), [])
        w.describe()
        self.assertEqual(w.check(), [])


if __name__ == "__main__":
    unittest.main()
