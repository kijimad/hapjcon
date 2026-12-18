#!/usr/bin/env python3
"""hapjcon の診断ログ (-log) からメトリクスを計算し、目標に対する合否を出す。

使い方: python3 tools/metrics.py LOG [LOG...]
"""
import collections
import re
import sys
from datetime import datetime, timedelta

# (キー, 説明, 単位, 目標, 比較) 。比較は "<=" か ">="
TARGETS = [
    ("latency_p99", "操作→送信 p99 (休みによる後回しを含む)", "ms", 20, "<="),
    ("latency_p50", "操作→送信 p50", "ms", 1, "<="),
    ("skew_p99", "台間の送信ずれ p99", "ms", 2, "<="),
    ("click_bad", "クリック長が 12-20ms を外れた率", "%", 0, "<="),
    ("click_lost", "クリック欠落率 (送られずに上書き)", "%", 1, "<="),
    ("disconnects", "切断回数 / 時間", "/h", 0, "<="),
    ("report_loss", "入力レポート欠落率 (timer 基準)", "%", 2, "<="),
    ("report_late", "入力レポート遅延率 (30ms超、欠落なし)", "%", 5, "<="),
    ("silent_sec", "レポート途絶秒数 (stats reports=0)", "s", 0, "<="),
    ("write_peak", "1秒あたり書き込み数の最大 (1台)", "/s", 40, "<="),
    ("stick_stuck", "スティックが倒した判定のまま 3秒超", "回", 0, "<="),
]

LINE = re.compile(r"^(\d\d:\d\d:\d\d\.\d+) (.*)$")


def parse(paths):
    # ログは時刻のみなので、時刻が大きく戻ったら日付をまたいだとみなす
    day, prev = timedelta(0), None
    for p in paths:
        for raw in open(p, encoding="utf-8"):
            m = LINE.match(raw.rstrip("\n"))
            if m:
                t = datetime.strptime(m.group(1), "%H:%M:%S.%f")
                if prev and t + day < prev - timedelta(hours=12):
                    day += timedelta(days=1)
                prev = t + day
                yield prev, m.group(2)


def pct(xs, q):
    xs = sorted(xs)
    return xs[min(len(xs) - 1, int(q * len(xs)))] if xs else None


def ms(a, b):
    return (b - a).total_seconds() * 1000


def analyze(events):
    pending = {}          # jc -> play 時刻 (未送信)
    play_writes = collections.defaultdict(dict)  # play 時刻 -> {jc: 送信時刻}
    started = {}          # jc -> 一打の送信時刻
    jcs = set()
    lat, clicks, plays, lost = [], [], 0, 0
    stats = collections.Counter()
    disconnects, t0, t1 = 0, None, None
    engaged_at, stuck = {}, 0
    for t, rest in events:
        t0 = t0 or t
        t1 = t
        if rest.startswith("play "):
            plays += 1
            for jc in jcs:
                if jc in pending:
                    lost += 1
                pending[jc] = t
            continue
        if rest.startswith("connect "):
            jcs.add(rest.split(" ", 1)[1].split(" calibrated")[0])
            continue
        if rest.startswith("disconnect "):
            disconnects += not rest.endswith("err=<nil>")  # 終了時の正常停止は数えない
            jcs.discard(rest.split(" ", 1)[1].split(" err=")[0])
            continue
        m = re.match(r"(Joy-Con \(.\)|Pro Controller) (.*)", rest)
        if not m:
            continue
        jc, ev = m.groups()
        se = re.match(r"stick (?:engaged=(\w+)|recenter)", ev)
        if se:
            if se.group(1) == "true":
                engaged_at[jc] = t
            elif jc in engaged_at:
                stuck += ms(engaged_at.pop(jc), t) > 3000
            continue
        w = re.match(r"write (\w+)", ev)
        if w:
            kind = w.group(1)
            stats[(jc, t.replace(microsecond=0))] += 1
            if kind == "stop":
                if jc in started:
                    clicks.append(ms(started.pop(jc), t))
            else:
                started[jc] = t
                if jc in pending:
                    p = pending.pop(jc)
                    lat.append(ms(p, t))
                    play_writes[p][jc] = t
            continue
        s = re.match(r"stats reports=(\d+) lost=(\d+) late=(\d+)", ev)
        if s:
            r, l, lt = map(int, s.groups())
            stats["reports"] += r
            stats["lost"] += l
            stats["late"] += lt
            stats["silent"] += r == 0
            stats["has_stats"] = 1
    lost += len(pending)
    hours = max(ms(t0, t1) / 3.6e6, 1e-9) if t0 else 1e-9
    skews = [ms(min(v.values()), max(v.values())) for v in play_writes.values() if len(v) > 1]
    per_sec = [v for k, v in stats.items() if isinstance(k, tuple)]
    total = stats["reports"] + stats["lost"]
    has = stats["has_stats"]
    return {
        "latency_p99": pct(lat, 0.99),
        "latency_p50": pct(lat, 0.5),
        "skew_p99": pct(skews, 0.99),
        "click_bad": 100 * sum(not 12 <= c <= 20 for c in clicks) / len(clicks) if clicks else None,
        "click_lost": 100 * lost / plays if plays else None,
        "disconnects": disconnects / hours,
        "report_loss": 100 * stats["lost"] / total if has and total else None,
        "report_late": 100 * stats["late"] / stats["reports"] if has and stats["reports"] else None,
        "silent_sec": stats["silent"] if has else None,
        "write_peak": max(per_sec) if per_sec else None,
        "stick_stuck": stuck,
    }, {"span_min": ms(t0, t1) / 60000 if t0 else 0, "plays": plays, "clicks": len(clicks)}


def main():
    if len(sys.argv) < 2:
        sys.exit(__doc__)
    res, info = analyze(parse(sys.argv[1:]))
    print(f"期間 {info['span_min']:.1f} 分 / 操作 {info['plays']} 回 / クリック {info['clicks']} 回\n")
    print(f"{'':4}{'メトリクス':<40}{'値':>10}{'目標':>12}")
    fails = 0
    for key, desc, unit, target, op in TARGETS:
        v = res[key]
        if v is None:
            mark, val = "  - ", "n/a"
        else:
            ok = v <= target if op == "<=" else v >= target
            fails += not ok
            mark, val = ("OK  " if ok else "NG  "), f"{v:.1f}"
        print(f"{mark}{desc:<40}{val:>10}{op + ' ' + str(target) + unit:>12}")
    sys.exit(1 if fails else 0)


if __name__ == "__main__":
    main()
