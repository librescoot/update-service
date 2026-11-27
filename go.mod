module github.com/librescoot/update-service

go 1.25

require (
	github.com/alicebob/miniredis/v2 v2.38.0
	github.com/klauspost/compress v1.18.0
	github.com/librescoot/librescoot-mender-status v0.1.0
	github.com/librescoot/redis-ipc v0.15.5-0.20261111175103-0bca8184dc69
	golang.org/x/sys v0.30.0
)

// Temporary pin to klauspost/compress#1313 (arm32 zstd seqdec asm) until merged upstream.
replace github.com/klauspost/compress => github.com/teal-bauer/compress v1.20.5-0.20261127101720-86841ed8bc34

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
	github.com/redis/go-redis/v9 v9.18.0 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.uber.org/atomic v1.11.0 // indirect
)
