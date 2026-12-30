# Ceo Downloader

Pengelola unduhan kecil untuk Windows. Berjalan di belakang layar, jadi jendela atau browser boleh ditutup.
Mesin unduhnya [aria2](https://github.com/aria2/aria2) (16 koneksi per berkas).

- Lanjut otomatis setelah internet putus, aplikasi dimatikan paksa, atau laptop restart (ikut menyala saat login).
- Link yang sama tidak membuat unduhan dobel; baris lama yang diteruskan.
- Link kedaluwarsa: **Ganti link**, bagian yang sudah terunduh tetap dipakai.
- Menyambung berkas setengah jadi dari browser.
- Batas kecepatan total dan per unduhan, antrean dengan prioritas, jadwal jam, cek SHA-256.
- Beranda dengan grafik kecepatan, disk, internet laptop, CPU, RAM, dan penyimpanan; peta potongan berkas.
- Riwayat, pengelola penyimpanan (sisa unduhan, berkas terbesar, buang ke Recycle Bin).
- Folder simpan bisa diatur, dipilah per jenis, atau dipilih per unduhan.
- Proxy, User-Agent, tidur/matikan laptop setelah selesai, tema.

## Pasang

Butuh Go 1.22+ dan Microsoft Edge.

    powershell -ExecutionPolicy Bypass -File build.ps1

Kalau sedang ada unduhan, `build.ps1` menunggu sampai selesai sebelum memperbarui.

Tes: `bash test.sh`

Data ada di `%LOCALAPPDATA%\CeoDownloader`. API lokal di `127.0.0.1:6877`, wajib header `X-Ceo-Token` (isi berkas `token`).
aria2 berlisensi GPL-2.0; tidak disimpan di repo ini, diunduh saat build.
