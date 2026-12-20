# QA Backend dan Kontrak Klien

## Pemeriksaan kandidat

| Area | Pemeriksaan | Bukti selesai |
| --- | --- | --- |
| Build Go | `go build ./...`, `go vet ./...`, `go mod tidy -diff` | Semua perintah selesai dengan exit 0 |
| Unit dan race | `go test ./...`, `go test -race ./...` | Semua paket lulus. Simpan tes PostgreSQL dan Redis sebagai pemeriksaan terpisah. |
| Kontrak klien | `go test ./cmd/api -run TestOpenAPIRoutes`, `npx --yes @redocly/cli@2.97.0 lint --extends=spec docs/Api/OpenApi.yaml` | Kontrak valid. Operasi v1 pada router dan spesifikasi cocok. |
| PostgreSQL 18 | Jalankan migrasi pada basis data terisolasi. Seed `platform_reference.sql` dan `test_fixtures.sql` dua kali. | Migrasi dan verifikasi rollback lulus. Jumlah baris stabil. Koneksi tes menggunakan `cassy_app` dan `cassy_migrator` sesuai perannya. |
| Redis 8 | Atur `TEST_REDIS_ADDR` menuju Redis QA. | Tes pembatas request dengan dua client Redis lulus. |
| Alur bisnis | Dengan DSN QA terisi, jalankan `go test -count=1 -p 1 -timeout 10m ./...` | Pesanan, kuotasi, pembayaran, refund, RLS, idempotensi, perangkat, promosi, kuota paket, dan realtime lulus. |
| Web | Jalankan `typecheck`, `test:unit`, `build`, dan E2E di CassyClient. | Kontrak dipakai oleh PWA, termasuk nomor antrean berupa string. |
| Android | Uji login, pairing, POS, dan kegagalan koneksi dari UI WSA-Next atau emulator Linux CI. | Catat APK dan endpoint uji, hasil setiap alur, dan perangkat yang dipakai. |
| Infra | Build API dengan Podman. Uji konfigurasi Nginx dan pencocokan ingress Cloudflare. | Probe readiness melalui proxy lulus dan URL yang membawa token tersamarkan di log. Konfigurasi Compose menyediakan healthcheck saat image memakai format OCI. |
| Cadangan | Jalankan drill cadangan dan pemulihan dengan PostgreSQL QA dan S3 stand-in. | Pemulihan lulus dengan role aplikasi, dan pengaman basis data produksi tetap diuji. |

Gunakan `net/http/httptest` untuk handler dan adapter HTTP. Pakai PostgreSQL nyata untuk Row-Level Security (RLS), transaksi, dan penguncian. Pakai Redis nyata untuk pemeriksaan lintas instance. Tes rute memakai parser YAML yang juga digunakan Gin.

## Rute dan pengaturan lokal

- PWA dan Android mengambil kontrak dari [OpenApi.yaml](../Api/OpenApi.yaml). Rute perangkat `GET /api/v1/device/profile` memakai `DeviceCredential`. `GuestOrderSummary.queue_number` berupa string dan bisa membawa prefiks.
- Rute transisi purchase order adalah tiga operasi POST, masing-masing berakhiran `/send`, `/cancel`, atau `/close`. Staf dapat membatalkan panggilan pelayan lewat `POST /api/v1/store/service-requests/{id}/cancel`.
- Gunakan Podman rootless di WSL 2. Jalankan `Docker/Scripts/ComposeControl.ps1 Dev ps` dari Windows untuk memeriksa stack. Konfigurasi development memetakan Nginx ke port loopback `18089`. Untuk WSA-Next, siapkan alamat API yang dapat dijangkau oleh aplikasi melalui pengaturan perangkat.
- Contoh `Docker/Cloudflare/LocalIngress.example.yml` memetakan hostname QA ke Nginx. Validasi aturan dengan `cloudflared tunnel --config LocalIngress.example.yml ingress validate` dan uji kecocokan dengan `ingress rule`. Simpan konfigurasi tunnel dan kredensial aktif di luar Git.
- Pemeriksaan Actions kandidat bisa dibaca dengan `gh run list -w ci.yml` dan `gh run view <id> --log-failed`. Cocokkan SHA run sebelum mengaitkan hasilnya dengan perubahan lokal.

## Verifikasi integrasi

Pada 20 Desember 2026, Go 1.27.5 menjalankan seluruh paket dengan race detector pada PostgreSQL 18 bersih, 87 migrasi, kedua seed CI, dan Redis. Semua paket lulus. Cakupan mencakup refund parsial, kuota promosi, perangkat, sinkronisasi offline, struk, laporan, kanal penjualan, keamanan, permintaan layanan, shift, OTP, badge staf, split, pesanan, kartu stempel, meja, void, autentikasi, pembayaran, dan transaksi.

- Refund parsial dengan kunci idempotensi yang sama mengembalikan hasil sebelumnya untuk pilihan item yang sama. Perubahan pilihan item menghasilkan HTTP 409.
- Pesanan yang telah mengambil harga promo tetap dapat dibayar. Jika pembayaran mencatat pemakaian di atas kuota, transaksi diberi penanda dan kuotasi baru memakai harga normal.
- Podman menjalankan migrasi dan probe HTTP API melalui Nginx pada stack E2E. Hasil pengujian browser dan emulator kandidat diperiksa melalui status GitHub pada SHA kandidat.
