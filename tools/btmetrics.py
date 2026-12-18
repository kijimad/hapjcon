#!/usr/bin/env python3
"""btmon の記録から、Joy-Con リンクの無線側のメトリクスを出す。

    sudo btmon -w bt.snoop        # 記録 (hapjcon -log と同時に)
    btmon -r bt.snoop > bt.txt    # テキスト化
    python3 tools/btmetrics.py bt.txt

見るもの:
  - sniff 時間率と、書き込みのうち sniff 中に出たものの数
  - Exit Sniff → Active までの時間 (書き込みのたびにホストが sniff を抜けるコスト)
  - 書き込み → Number of Completed Packets (アダプタが実際に送り終えるまで = 無線側の出力遅延)
  - 受信間隔 (モード別、30ms 超の率)
ハンドル番号は接続ごとに変わる。dlen 54 の ACL を Joy-Con とみなす。
"""
import re,sys,collections
lines=open(sys.argv[1]).read().splitlines()
hdr=re.compile(r'^([<>@=]) (.*?)\s+(?:#\d+ )?\[hci0\] ([\d.]+)$')
ev=[]  # (t, 向き, 見出し, 本文行)
cur=None
for l in lines:
    m=hdr.match(l)
    if m:
        cur=[float(m.group(3)),m.group(1),m.group(2).strip(),[]]; ev.append(cur)
    elif cur: cur[3].append(l.strip())
def field(body,name):
    for b in body:
        if b.startswith(name+':'): return b.split(':',1)[1].strip()
JOY={}  # Joy-Con のハンドル: dlen 54 の受信があるものを自動検出
for t,d,title,body in ev:
    m=re.match(r'ACL: Handle (\d+) flags \S+ dlen (\d+)',title)
    if m and d=='>' and m.group(2)=='54':
        JOY.setdefault(m.group(1),'')
pending_write=collections.defaultdict(list)
exit_at={}; exit_lat=collections.defaultdict(list); write_done=collections.defaultdict(list)
write_in_sniff=collections.Counter(); writes=collections.Counter()
mode={}
sniff_time=collections.defaultdict(float); last_mode_t={}
rx_gap_by_mode=collections.defaultdict(list); last_rx={}
for t,d,title,body in ev:
    m=re.match(r'ACL: Handle (\d+) flags \S+ dlen (\d+)',title)
    if m:
        h=m.group(1)
        if h not in JOY: continue
        if d=='<':
            writes[h]+=1; write_in_sniff[h]+= mode.get(h)=='Sniff'
            pending_write[h].append(t)
        else:
            if h in last_rx: rx_gap_by_mode[(h,mode.get(h,'?'))].append((t-last_rx[h])*1000)
            last_rx[h]=t
        continue
    if 'Exit Sniff Mode' in title and d=='<':
        h=field(body,'Handle').split()[0]; exit_at[h]=t; continue
    if title.startswith('HCI Event: Mode Change'):
        h=field(body,'Handle').split()[0]; md=field(body,'Mode').split()[0]
        if md=='Active' and h in exit_at: exit_lat[h].append((t-exit_at.pop(h))*1000)
        if h in last_mode_t and mode.get(h)=='Sniff': sniff_time[h]+=t-last_mode_t[h]
        mode[h]=md; last_mode_t[h]=t; continue
    if title.startswith('HCI Event: Number of Completed Pack'):  # btmon は長い見出しを '..' で切り詰める
        for b in body:
            mm=re.match(r'Handle: (\d+)',b)
            if mm:
                h=mm.group(1)
                if pending_write[h]: write_done[h].append((t-pending_write[h].pop(0))*1000)
span=ev[-1][0]-ev[0][0]
def st(v):
    v=sorted(v); 
    return f"n={len(v)} p50={v[len(v)//2]:.1f} p90={v[int(.9*len(v))]:.1f} max={v[-1]:.1f}ms" if v else "none"
print(f"span {span:.0f}s")
for h in JOY:
    print(f"handle {h}: writes={writes[h]} (in sniff: {write_in_sniff[h]}) sniff time={100*sniff_time[h]/span:.0f}%")
    print("   exit-sniff -> active :", st(exit_lat[h]))
    print("   write -> completed   :", st(write_done[h]))
    for md in ('Active','Sniff'):
        g=rx_gap_by_mode.get((h,md),[])
        if g: print(f"   rx gap in {md:6}: {st(g)}  >30ms={100*sum(x>30 for x in g)/len(g):.1f}%")
# Joy-Con 以外のリンクの送信量 (ヘッドホン等)
other=collections.Counter()
for t,d,title,b in ev:
    m=re.match(r'ACL: Handle (\d+)',title)
    if d=='<' and m and m.group(1) not in JOY: other[m.group(1)]+=1
for h,n in other.items(): print(f"other handle {h}: tx {n} packets ({n/span:.1f}/s)")
