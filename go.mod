module go.mau.fi/mautrix-slack

go 1.26.0

toolchain go1.27.4

tool go.mau.fi/util/cmd/maubuild

require (
	github.com/gabriel-vasile/mimetype v1.4.16
	github.com/lib/pq v1.12.3
	github.com/rs/zerolog v1.35.1
	github.com/slack-go/slack v0.24.0
	github.com/stretchr/testify v1.12.0
	github.com/yuin/goldmark v1.8.7
	go.mau.fi/util v0.11.2-0.20261208005826-acd4f4cf73e2
	golang.org/x/net v0.63.0
	gopkg.in/yaml.v3 v3.0.1
	maunium.net/go/mautrix v0.33.1-0.20261210112446-587aa9ef3d3c
)

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	github.com/coder/websocket v1.8.15 // indirect
	github.com/coreos/go-systemd/v22 v22.7.0 // indirect
	github.com/gorilla/websocket v1.5.0 // indirect
	github.com/mattn/go-colorable v0.1.14 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/mattn/go-sqlite3 v1.14.53 // indirect
	github.com/petermattis/goid v0.0.0-20261202000921-637b57f4e54c // indirect
	github.com/rs/xid v1.6.0 // indirect
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e // indirect
	github.com/tidwall/gjson v1.21.2 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.3.1 // indirect
	github.com/tidwall/sjson v1.2.12 // indirect
	go.mau.fi/zeroconfig v0.2.0 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/exp v0.0.0-20261204235906-32bfc6760be1 // indirect
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	gopkg.in/natefinch/lumberjack.v2 v2.2.1 // indirect
	maunium.net/go/mauflag v1.0.0 // indirect
)

replace github.com/slack-go/slack => github.com/beeper/slackgo v0.0.0-20261127154323-dab94d3c103a
