"""Scripted network histories fed to the REAL Python extension (golden output) and to the Go port (same input, same output).

A scenario is {name, settings, roles, cycles}; a cycle is {ts, pings[], dns[[server, latency], ...], dns_failed[]}.
Fixed clock, fixed values, nothing leaves the machine.
"""
START = 1_700_000_000
STEP = 30
GATEWAY, ROUTER = "172.17.0.1", "192.168.1.1"
SITES = ["fast.com", "google.com", "youtube.com", "1.1.1.1"]
DNS = ["8.8.8.8", "9.9.9.9", "1.1.1.1"]
NAME_SITES = [s for s in SITES if s[0].isalpha()]
ROLES = {GATEWAY: ["gateway", "Docker gateway"], ROUTER: ["router", "Router"],
         **{s: ["site", s] for s in SITES}, **{"dns:" + s: ["dns", "DNS " + s] for s in DNS}}


def ping(host, loss=0.0, latency=22.0, jitter=1.0, measured="auto", ts=0):
    ok = loss < 100
    r = {"host": host, "address": None if host == "fast.com" else host,
         "latency": latency if ok else 200.0, "jitter": jitter if ok else 60.0, "loss": float(loss), "sample_ts": ts}
    if measured != "auto":
        r["measured"] = measured
    return r


def cycle(i, cond, hosts=None):
    """cond(host, i) -> dict of ping kwargs overrides, or None for healthy; dns handled by cond("dns:<ip>", i)."""
    ts = START + i * STEP
    pings = []
    for h in hosts or [GATEWAY, ROUTER] + SITES:
        kw = cond(h, i) or {}
        pings.append(ping(h, ts=ts, **kw))
    dns, failed = [], []
    for s in DNS:
        d = cond("dns:" + s, i)
        if d == "silent":
            failed.append(s)
        else:
            dns.append([s, 4.0 + (i % 3) if not d else d["latency"]])
    return {"ts": ts, "pings": pings, "dns": dns, "dns_failed": failed}


def build(name, n, cond, settings=None, hosts=None, roles=None):
    return {"name": name, "settings": settings or {}, "roles": roles or ROLES,
            "cycles": [cycle(i, cond, hosts) for i in range(n)]}


def rng(a, b):
    return lambda i: a <= i < b


def all_scenarios():
    out = []
    # 1. WAN outage then 50% loss on the sites (the history seeded into the contract database)
    def wan(h, i):
        down = 20 <= i < 26
        if down and h not in (GATEWAY, ROUTER) and not h.startswith("dns:"):
            return {"loss": 100}
        if h.startswith("dns:"):
            return "silent" if down else None
        if 40 <= i < 46 and h in SITES:
            return {"loss": 50, "latency": 120.0, "jitter": 25.0}
    out.append(build("wan_outage_and_loss", 60, wan))

    # 2. a site that flaps (unstable, muted, stable again after half an hour of quiet)
    def flap(h, i):
        if h == "google.com" and 10 <= i < 50 and (i // 2) % 2 == 0:
            return {"loss": 100}
    out.append(build("flap", 140, flap))

    # 3. router: ignores ping while the internet works, then really down
    def router(h, i):
        if h == ROUTER and 5 <= i < 15:
            return {"loss": 100}
        if 20 <= i < 30 and (h == ROUTER or h in SITES):
            return {"loss": 100}
        if 20 <= i < 30 and h.startswith("dns:"):
            return "silent"
    out.append(build("router", 40, router))

    # 4. the docker gateway is down
    out.append(build("gateway_down", 20, lambda h, i: {"loss": 100} if h == GATEWAY and 4 <= i < 12 else None))

    # 5. one DNS server silent, then all of them while pings work
    def dnsp(h, i):
        if h == "dns:9.9.9.9" and 5 <= i < 12:
            return "silent"
        if h.startswith("dns:") and 20 <= i < 28:
            return "silent"
    out.append(build("dns_partial_then_all", 36, dnsp))

    # 6. names do not resolve (pings by IP work)
    out.append(build("names_fail", 30, lambda h, i: {"loss": 100} if h in NAME_SITES and 8 <= i < 20 else None))

    # 7. degraded metrics
    def degr(h, i):
        if h == "youtube.com" and 4 <= i < 10:
            return {"latency": 200.0, "jitter": 10.0}
        if h == ROUTER and 8 <= i < 16:
            return {"loss": 15, "latency": 30.0, "jitter": 95.0}
        if h == "dns:8.8.8.8" and 12 <= i < 18:
            return {"latency": 300.0}
        if h == "google.com" and i == 20:
            return {"loss": 33.3333333, "latency": 149.99, "jitter": 79.99}
    out.append(build("degraded", 30, degr))

    # 8. alerts disabled: history and events are kept, no notification is queued
    out.append(build("disabled", 30, lambda h, i: {"loss": 100} if h in SITES and 5 <= i < 15 else None,
                     settings={"enabled": False}))

    # 9. custom thresholds and counts
    def custom(h, i):
        if h == "google.com" and 5 <= i < 12:
            return {"loss": 6, "latency": 90.0}
        if h == "fast.com" and 8 <= i < 11:
            return {"loss": 100}
    out.append(build("custom_thresholds", 30, custom,
                     settings={"confirm_samples": 3, "recovery_samples": 1, "loss_pct": 5.0, "latency_ms": 80.0}))

    # 10. several sites down, only some come back (partial recovery), then the rest
    def part(h, i):
        if h in SITES and 5 <= i < 20 and not (h in ("fast.com", "google.com") and i >= 12):
            return {"loss": 100}
    out.append(build("partial_recovery", 36, part))

    # 11. a result without the "measured" key, an unmeasured one, and a stale timestamp
    def odd(h, i):
        if h == "google.com" and i in (3, 4, 5, 6):
            return {"loss": 100, "measured": False}
        if h == "youtube.com" and i in (2, 3):
            return {"loss": 50, "latency": 40.0, "jitter": 3.0, "measured": True}
    sc = build("odd_results", 12, odd)
    for p in sc["cycles"][3]["pings"]:
        p.pop("measured", None)
    sc["cycles"].insert(6, dict(sc["cycles"][4], ts=sc["cycles"][4]["ts"] - 1))  # older than the last stored cycle: skipped
    out.append(sc)

    # 12. many failing targets: the message is cut on a line boundary
    many = ["site%02d-%s.example.net" % (k, "x" * 40) for k in range(70)]
    roles = {GATEWAY: ROLES[GATEWAY], ROUTER: ROLES[ROUTER], **{s: ["site", None] for s in many},
             **{"dns:" + s: ["dns", "DNS " + s] for s in DNS}}
    out.append(build("many_targets", 14, lambda h, i: {"loss": 100} if h in many and 4 <= i < 10 else None,
                     hosts=[GATEWAY, ROUTER] + many, roles=roles))

    # 13. a name with control characters and a backslash
    weird = {GATEWAY: ROLES[GATEWAY], ROUTER: ["router", "My\nRouter\\x"], "google.com": ["site", "Goo\tgle"],
             **{"dns:" + s: ["dns", None] for s in DNS}}
    out.append(build("weird_names", 14, lambda h, i: {"loss": 100} if h in (ROUTER, "google.com") and 4 <= i < 9 else None,
                     hosts=[GATEWAY, ROUTER, "google.com"], roles=weird))
    return out
