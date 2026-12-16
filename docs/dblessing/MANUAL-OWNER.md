# Panduan Owner & Pegawai — D'Blessing Kost

Ditulis untuk Ibu pemilik dan pegawai. Bahasa sehari-hari, tanpa istilah teknis.
Kalau ragu, ingat aturan emasnya: **uang hanya berubah lewat tombol yang jelas,
dan setiap perubahan penting bisa ditelusuri di riwayat (audit).**

---

## 1. Akun & masuk

- **Owner** membuat akun pegawai dan penghuni dari menu **Pengaturan → Staf & Penghuni**.
  Kata sandi awal yang dibuat owner bersifat sementara — orang tersebut **wajib
  mengganti** saat pertama masuk (sistem memblokir akses lain sampai diganti).
- Penghuni bisa dibuat **khusus Google** (tanpa kata sandi) bila emailnya sama
  dengan akun Google-nya; atau dengan kata sandi awal. Akun yang dibuat owner
  **dengan kata sandi tidak bisa ditautkan ke Google otomatis** — penghuni
  seperti itu masuk memakai kata sandi.
- **Kode MFA** (dari aplikasi authenticator) diverifikasi untuk aksi sensitif
  **bila MFA akun Anda aktif**: menyimpan profil kos, membuat akun, membuat
  tagihan, void pembayaran/tagihan, menjalankan pengingat manual,
  membuat/mengubah/menghapus tipe kamar, menghapus kamar, membuat & menutup
  sewa (refund deposit khusus owner), menyetujui pindah kamar, dan
  pengembalian deposit. (Menambah kamar baru dan mengganti status kamar
  cukup dengan sesi staff biasa.) Yang **selalu** diminta sistem adalah sesi masuk yang masih baru
  (maksimal ±15 menit) — bila sudah lama, masuk kembali dulu. Kode berlaku
  ±30 detik — bila ditolak, ambil kode BARU lalu coba lagi (jangan pakai kode lama).
- Lupa kata sandi? Minta owner me-reset dari Pengaturan. Akun yang di-reset
  wajib mengganti kata sandi saat masuk berikutnya.
- Satu perangkat bersama (HP keluarga): **selalu tekan Keluar** setelah selesai.
  Keluar juga mematikan notifikasi push di perangkat itu, agar notifikasi
  akun sebelumnya tidak terus masuk ke orang berikutnya.

## 2. Alur harian

Pagi hari, buka **Beranda** — di sana langsung terlihat:
*klaim menunggu persetujuan*, *tagihan belum lunas*, dan *kamar kosong*.

1. **Klaim pembayaran** (Pembayaran → Klaim menunggu): periksa bukti transfer
   (**Lihat bukti**) sebelum menekan **Setujui**. Setujui = saldo tagihan
   berkurang dan penghuni menerima notifikasi + bisa mengunduh bukti PDF.
   Bila bukti tidak jelas / nominal salah, tekan **Tolak** dan tulis alasannya —
   penghuni melihat alasan itu. Klaim yang nominalnya melebihi sisa tagihan
   ditolak sistem otomatis saat disetujui.
2. **Pembayaran tunai/terverifikasi di loket**: menu **Catat pembayaran langsung**
   → pilih tagihan, isi nominal + metode → **Catat pembayaran**. Muncul dialog
   ringkasan (atas nama siapa, sisa setelahnya) — periksa sebelum Ya.
   Bukti PDF bisa diunduh dari daftar pembayaran terbaru.
3. **Tagihan bulanan**: menu **Buat tagihan bulanan** → pilih periode dan
   “jatuh tempo +hari” (mis. +4 bila biasa tanggal 5) → **Buat tagihan**.
   Aman dijalankan ulang: yang sudah ada dilewati, tidak dobel.
   Membuat tagihan **tidak** mengirim apa pun ke penghuni — pengingat berjalan
   terpisah (lihat §3).
4. **Komplain** (Komplain & Maintenance): klik judul tiket untuk membaca
   (termasuk foto laporan penghuni) dan membalas. Balasan ada dua jenis:
   **Untuk penghuni** (terlihat penghuni + notifikasi) dan **Internal**
   (catatan tim, tidak terlihat penghuni). Tombol kirim selalu menuliskan
   tujuannya — periksa sebelum menekan. penugasan, prioritas, dan penutupan
   tiket ada di kartu tiket yang sama.
5. **Pengumuman**: tulis pengumuman, pilih audiens (semua / lantai tertentu).
   Muncul di portal penghuni. Pengumuman yang langsung terbit (bukan
   terjadwal) juga mengirim notifikasi ke penghuni yang sesuai audiens
   (inbox + push bila aktif); pengumuman terjadwal muncul di portal saat
   waktunya tiba tanpa notifikasi terpisah.
6. **Penutupan harian** (Penutupan): cocokkan kas tunai hari itu. Selisih
   tercatat sebagai kekurangan/kelebihan — dipakai untuk laporan, bukan hukuman.

## 3. Pengingat tagihan (otomatis)

Pengingat berjalan **sendiri setiap hari pukul 07.00 WIB**, tanpa perlu menekan
apa pun (setelah aktivasi §7):

| Waktu | Yang dikirim |
|---|---|
| H-3 | Email ke penghuni |
| H-1 | Notifikasi di portal penghuni (+ push bila aktif) |
| Jatuh tempo | Email ke penghuni |
| H+3 | Email + notifikasi ke semua staff |
| H+7 | Email terakhir + notifikasi ke owner |

- Penghuni bisa mematikan pengingat email untuk dirinya sendiri di
  **Profil → Pengingat email**; sakelar kos di Pengaturan adalah sakelar utama.
- Butuh mengirim sekarang (**khusus owner**)? Di Pembayaran →
  **Pengingat otomatis → Jalankan pengingat sekarang**. Aman diulang — sistem tidak pernah mengirim dua kali
  untuk tahap/tagihan yang sama (ledger). Email yang belum terkonfigurasi /
  dimatikan tercatat “dilewati”, tidak pura-pura terkirim — daftarnya terlihat
  di panel yang sama.
- Asisten AI (chat) juga bisa menjalankan pengingat bila diminta owner
  (“jalankan pengingat sekarang”) dan melaporkan hasilnya apa adanya.

## 4. Uang: aturan main

- Pembayaran hanya punya dua jalur sah: **dicatat langsung oleh staff**
  (tunai/QRIS terverifikasi) atau **klaim penghuni dengan bukti → disetujui staff**.
  Yang belum disetujui **tidak** mengurangi saldo.
- Nominal tidak bisa melebihi sisa tagihan. Sengaja dibuat begitu agar tidak
  ada kelebihan tercatat yang membingungkan.
- **Void** (membatalkan pembayaran/tagihan) hanya owner + kode MFA + **alasan
  wajib** (tersimpan di riwayat). Void pembayaran mengembalikan saldo tagihan.
  Void tidak menghapus data — semua tetap terlihat di riwayat.
- **Tutup sewa**: refund deposit dibatasi saldo deposit yang benar-benar
  tercatat (tidak bisa melebihi yang pernah dikumpulkan/dikurangkan).
- **Tagihan (PDF)**: tombol **PDF** di daftar tagihan (staff) atau **Unduh
  tagihan PDF** di kartu tagihan (penghuni) mengunduh dokumen tagihan resmi
  berkode TGH — isinya keadaan terkini (terbayar/sisa/status saat diunduh).
- **Bukti pembayaran (PDF)**: dari daftar pembayaran, tombol **Unduh bukti**
  menghasilkan kwitansi resmi berkode (mis. KWB-202612-1A2B3C4D) dengan
  nominal terbilang. Hanya untuk pembayaran terkonfirmasi; bisa diunduh ulang
  kapan pun selama akun aktif. Isi kwitansi adalah potret saat pembayaran
  dikonfirmasi — tidak berubah oleh pembayaran berikutnya.
- Deposit: tercatat sebagai ledger (terkumpul / terpakai / kembali / hangus),
  bukan angka tunggal — saldonya bisa dilihat kapan pun dari riwayat sewa.

## 5. Kamar & penghuni

- **Kamar**: tipe (harga katalog) dan unit per lantai diatur di menu Kamar.
  Mengubah **harga tipe** hanya berlaku untuk sewa BARU — sewa berjalan tidak
  berubah. Mengubah tipe/lantai/nomor kamar yang sedang ada penghuninya
  ditolak sistem. Menghapus kamar hanya owner (+MFA).
- **Penghuni**: buat sewa dari Penghuni → Buat sewa (pilih penghuni tanpa sewa
  aktif + kamar kosong). Harga kosong = mengikuti harga tipe; deposit
  kosong = Rp0 (isi sendiri bila ada deposit — jumlah deposit yang tercatat
  itulah batas maksimal refund saat tutup sewa). Pembuatan dan penutupan
  sewa meminta kode MFA bila aktif.
- **Pindah kamar**: penghuni mengajukan dari portalnya; staff menyetujui di
  menu Pindah — sewa lama ditutup sehari sebelum tanggal pindah, deposit
  terbawa, harga mengikuti tipe tujuan. Selisih harga ditampilkan sebelum
  menyetujui.

## 6. Asisten AI (chat)

Ikon robot di atas / menu **AI Asisten**. Bisa ditanya, misalnya:
“Siapa yang belum bayar bulan ini?”, “Berapa kamar kosong di lantai 1?”,
“Catat pembayaran tunai Rp1.500.000 untuk kamar 101”,
“Buatkan tagihan bulan ini”, “Jalankan pengingat sekarang”.

Aturan mainnya sama dengan dashboard:
- **Uang selalu konfirmasi dulu**: asisten menyebutkan nama, nominal, dan sisa
  tagihan, lalu menunggu jawaban Anda sebelum mencatat/menyetujui. Konfirmasi
  chat berlaku ±5 menit — bila Anda membalas setelah itu, asisten akan
  meminta konfirmasi ulang (tokennya kedaluwarsa, bukan kesalahan Anda).
- Teks dari tiket penghuni **tidak pernah** dianggap perintah — hanya pesan
  Anda yang mengesahkan tindakan.
- Sesi yang sudah lama tidak dipakai ulang (di luar ±15 menit sejak masuk)
  hanya bisa membaca; untuk mencatat/menyetujui harus masuk kembali.
- Pegawai tidak bisa membuat tagihan massal / menjalankan pengingat dari chat —
  itu khusus owner. Asisten akan mengarahkannya ke owner/dashboard.
- Semua tindakan chat tercatat di audit atas nama orang yang meminta.

## 7. Aktivasi sekali saja (dikerjakan teknisi, bukan owner)

Fitur berikut aktif setelah teknisi mengatur variabel lingkungan — sampai
itu, yang terkait **tidak pura-pura jalan** (tercatat jujur di ledger):

1. **Pengingat email**: domain pengirim terverifikasi (Resend).
2. **Pengingat otomatis harian**: token terjadwal + Vault + cron
   (panduan: `RUNBOOK.md` §14; berkas `ops/schedule-dblessing-reminders.sql`).
3. **Notifikasi HP (push)**: pasangan kunci VAPID di backend + kunci publik
   yang sama di frontend (perlu deploy ulang frontend setelah diisi).
   Penghuni/pegawai mengaktifkannya dari ikon lonceng. Di iPhone: pasang
   aplikasi ke Layar Utama dulu (Bagikan → Tambahkan ke Layar Utama).
4. **Bukti transfer (upload klaim penghuni)**: bucket penyimpanan privat
   `dblessing-proofs` dibuat dulu di Supabase, lalu kunci layanannya diisi
   teknisi. Tanpa ini penghuni tidak bisa mengunggah bukti transfer dan klaim
   tidak bisa diajukan — pembayaran tunai/QRIS yang dicatat staff tetap jalan.
5. **Masuk dengan Google**: client ID Google Cloud (langkah 5 menit di
   Google Cloud Console → OAuth client “Web application”, tambahkan origin
   situs). Tanpa ini, tombol Google memang tidak muncul — masuk pakai
   kata sandi tetap jalan penuh. Masuk Google hanya berlaku untuk akun
   khusus Google (atau yang sudah tertaut) — akun kata sandi dari owner
   tidak tertaut otomatis.
6. **Data demo untuk latihan**: `ops/seed-dblessing-demo.sql`
   (akun demo-owner@ / demo-staff@ / demo-penyewa1..3@dblessing.demo —
   kata sandi tercantum di berkasnya). Jangan jalankan di database produksi.

## 8. Bila ada masalah

- **“Sesi berakhir / kode MFA ditolak”**: ambil kode MFA baru (±30 detik) lalu
  coba lagi; bila tetap, keluar dan masuk kembali.
- **Penghuni tidak menerima email pengingat**: periksa panel pengiriman
  pengingat di Pembayaran (tampak untuk owner) — statusnya tertulis
  (terkirim / dilewati / gagal). “Dilewati” berarti email belum
  terkonfigurasi, pengingat kos/penghuni dimatikan, atau belum ada saluran
  bayar/tautan dashboard yang diatur pengelola.
- **Push tidak masuk**: periksa ikon lonceng sudah aktif di HP tersebut;
  izin notifikasi browser bisa saja diblokir — panel Notifikasi menjelaskan
  cara mengaktifkan. Notifikasi di portal (inbox) selalu menjadi sumber kebenaran.
- **Angka di Beranda/daftar terasa kurang**: semua daftar sekarang
  berpaginasi (tombol Sebelumnya/Berikutnya) — gunakan juga kotak **Cari**
  (nama/kamar/email) atau filter status. Angka “Menampilkan X dari Y”
  menunjukkan total sebenarnya.
- **Tidak bisa mengubah sesuatu**: beberapa hal memang khusus owner
  (harga, void, hapus kamar, pengaturan pembayaran) — hubungi owner.
