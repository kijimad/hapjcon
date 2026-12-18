```
sudo tee /etc/modprobe.d/blacklist-nintendo.conf <<< "blacklist hid_nintendo"
sudo modprobe -r hid_nintendo
```

## 診断ログとメトリクス

### アプリの診断ログ

```
go run . -log hapjcon.log
```

操作の検出 (`button` / `stick`)、全台への再生予約 (`play`)、振動の送信 (`write`)、
入力レポートの途切れ (`report gap`)、1秒ごとの集計 (`stats`)、接続・切断を時刻付きで記録する。
`-log` を付けなければ何も記録しない。

### メトリクス

```
python3 tools/metrics.py hapjcon.log
```

応答性 (操作→送信の遅れ・台間のずれ)、感触 (クリック長・欠落)、安定性 (切断・レポート欠落/遅延・書き込み頻度) を
目標と比べて表にする。目標を外れた項目があれば終了コード 1。

### 無線側の記録 (btmon)

アプリのログでは見えない、アダプタが実際に送り終えるまでの時間や sniff モードの切り替え、切断理由を見る。
アプリのログと同時に取る。

```
sudo btmon -w bt.snoop          # 別の端末で。Ctrl+C で終了
btmon -r bt.snoop > bt.txt
python3 tools/btmetrics.py bt.txt
```

### ログの再生

記録した操作のタイミングを送信スケジューラに流し、送信方式の変更を実機なしで比べる。

```
HAPJCON_REPLAY=hapjcon.log go test -run TestReplayLog -v
```

`*.log` と `*.snoop` は `.gitignore` で除外している。
