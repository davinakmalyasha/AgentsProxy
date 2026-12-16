package shared

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
)

// ErrorBody is the dblessing error envelope:
//
//	{"error": "<pesan Indonesia untuk pengguna>", "code": "<kode stabil>"}
//
// The `error` field stays a string so the platform-compatible
// consumers (and the Next.js ProxyError) keep working; `code` is the
// additive machine-readable field new clients branch on instead of
// matching prose. Every handler in projects/dblessing writes errors
// through WriteJSONError so no English/internal string reaches a
// tenant, pegawai or owner.
type ErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

type errorEntry struct {
	code string
	text string
}

// errorCatalog maps the stable internal error key used in handler
// code to its machine code + Indonesian user-facing text. Keys are
// the literals the handlers already passed to the old writer, so the
// catalog doubles as a dictionary of every client-facing error the
// project can emit. TestErrorCatalog_Complete scans the backend
// packages and fails when a handler uses a key missing here.
var errorCatalog = map[string]errorEntry{
	// ---- auth / identity / step-up ------------------------------------
	"internal": {
		code: "internal_error",
		text: "Terjadi kesalahan pada server. Coba lagi beberapa saat lagi.",
	},
	"identity not resolved": {
		code: "identity_unresolved",
		text: "Identitas pengguna tidak dikenali. Silakan masuk kembali.",
	},
	"auth unavailable": {
		code: "auth_unavailable",
		text: "Layanan autentikasi sedang tidak tersedia. Coba lagi sebentar.",
	},
	"password change required": {
		code: "password_change_required",
		text: "Anda harus mengganti sandi terlebih dahulu sebelum melanjutkan.",
	},
	"staff session required": {
		code: "staff_required",
		text: "Aksi ini hanya dapat dilakukan oleh staf.",
	},
	"owner session required": {
		code: "owner_required",
		text: "Aksi ini hanya dapat dilakukan oleh owner.",
	},
	"penyewa session required": {
		code: "penyewa_required",
		text: "Aksi ini hanya dapat dilakukan oleh penghuni.",
	},
	"user session required": {
		code: "user_session_required",
		text: "Sesi pengguna diperlukan. Silakan masuk kembali.",
	},
	"forbidden for this role": {
		code: "forbidden_role",
		text: "Anda tidak memiliki izin untuk aksi ini.",
	},
	"recent authentication required": {
		code: "recent_auth_required",
		text: "Sesi login sudah lebih dari 15 menit. Keluar lalu masuk kembali untuk aksi ini.",
	},
	"too many MFA attempts; try again later": {
		code: "mfa_too_many_attempts",
		text: "Terlalu banyak percobaan MFA. Coba lagi beberapa menit lagi.",
	},
	"MFA code invalid or required": {
		code: "mfa_code_invalid",
		text: "Kode MFA tidak valid atau belum diisi.",
	},
	"current password required or invalid": {
		code: "current_password_invalid",
		text: "Sandi saat ini wajib diisi dan harus benar.",
	},
	"can only modify your own account": {
		code: "self_only",
		text: "Anda hanya dapat mengubah akun Anda sendiri.",
	},
	"field not allowed for your role": {
		code: "field_not_allowed",
		text: "Kolom tersebut tidak diizinkan untuk peran Anda.",
	},
	"invalid json": {
		code: "invalid_json",
		text: "Format data tidak valid.",
	},
	"invalid multipart form": {
		code: "invalid_form",
		text: "Formulir unggahan tidak valid.",
	},

	// ---- pages / filters / generic lookups ----------------------------
	"invalid limit": {
		code: "invalid_limit",
		text: "Batas jumlah data tidak valid.",
	},
	"invalid offset": {
		code: "invalid_offset",
		text: "Offset data tidak valid.",
	},
	"q too long": {
		code: "query_too_long",
		text: "Kata pencarian terlalu panjang.",
	},
	"not found": {
		code: "not_found",
		text: "Data tidak ditemukan.",
	},
	"no fields to update": {
		code: "no_fields",
		text: "Tidak ada perubahan untuk disimpan.",
	},
	"field too long": {
		code: "field_too_long",
		text: "Isian terlalu panjang.",
	},
	"invalid status": {
		code: "invalid_status",
		text: "Status tidak valid.",
	},
	"invalid status filter": {
		code: "invalid_status_filter",
		text: "Filter status tidak valid.",
	},
	"invalid user id": {
		code: "invalid_user",
		text: "Pengguna tidak valid.",
	},
	"invalid user_id": {
		code: "invalid_user",
		text: "Pengguna tidak valid.",
	},

	// ---- users --------------------------------------------------------
	"only penyewa accounts can be created here; pegawai goes through /v1/auth/register": {
		code: "penyewa_only_creation",
		text: "Hanya akun penghuni yang dapat dibuat di sini; akun pegawai dibuat lewat menu pengguna.",
	},
	"email invalid": {
		code: "invalid_email",
		text: "Format email tidak valid.",
	},
	"email already registered": {
		code: "email_taken",
		text: "Email sudah terdaftar. Gunakan email lain.",
	},
	"password must be at least 8 characters": {
		code: "password_too_short",
		text: "Sandi minimal 8 karakter.",
	},
	"password must be at most 72 bytes": {
		code: "password_too_long",
		text: "Sandi maksimal 72 byte.",
	},
	"full_name required": {
		code: "full_name_required",
		text: "Nama lengkap wajib diisi.",
	},
	"full_name invalid": {
		code: "invalid_full_name",
		text: "Nama lengkap tidak valid.",
	},
	"phone too long": {
		code: "phone_too_long",
		text: "Nomor telepon terlalu panjang.",
	},
	"invalid role filter": {
		code: "invalid_role_filter",
		text: "Filter peran tidak valid.",
	},
	"role changes are not supported here": {
		code: "role_change_unsupported",
		text: "Perubahan peran tidak didukung di sini.",
	},
	"cannot deactivate your own account": {
		code: "self_deactivate_forbidden",
		text: "Anda tidak dapat menonaktifkan akun Anda sendiri.",
	},
	"cannot disable password login on your own account": {
		code: "self_password_disable_forbidden",
		text: "Anda tidak dapat menonaktifkan login sandi pada akun Anda sendiri.",
	},
	"cannot deactivate the last active owner": {
		code: "last_owner",
		text: "Tidak dapat menonaktifkan owner aktif terakhir.",
	},
	"cannot disable password login on the last password-capable owner": {
		code: "last_password_owner",
		text: "Tidak dapat menonaktifkan login sandi pada owner terakhir yang memiliki sandi.",
	},
	"updated but session revocation failed; retry the change": {
		code: "session_revocation_failed",
		text: "Perubahan tersimpan tetapi sesi gagal dicabut. Ulangi perubahan sekali lagi.",
	},

	// ---- settings -----------------------------------------------------
	"late_fee_grace_days must be >= 0": {
		code: "invalid_late_fee_grace",
		text: "Masa tenggang denda tidak boleh negatif.",
	},
	"late_fee_amount_idr must be >= 0": {
		code: "invalid_late_fee_amount",
		text: "Nominal denda tidak boleh negatif.",
	},
	"late_fee_percent must be between 0 and 100": {
		code: "invalid_late_fee_percent",
		text: "Persentase denda harus antara 0 dan 100.",
	},
	"whatsapp invalid": {
		code: "invalid_whatsapp",
		text: "Nomor WhatsApp tidak valid.",
	},
	"hero_image_url_invalid": {
		code: "hero_image_url_invalid",
		text: "URL gambar hero harus https atau path situs (diawali /).",
	},
	"qris_image_url_invalid": {
		code: "qris_image_url_invalid",
		text: "URL gambar QRIS harus https atau path situs (diawali /).",
	},
	"kos_name_too_long": {
		code: "kos_name_too_long",
		text: "Nama kos maksimal 200 karakter.",
	},
	"tagline_too_long": {
		code: "tagline_too_long",
		text: "Tagline maksimal 300 karakter.",
	},
	"address_too_long": {
		code: "address_too_long",
		text: "Alamat maksimal 500 karakter.",
	},
	"maps_query_too_long": {
		code: "maps_query_too_long",
		text: "Kata kunci peta maksimal 500 karakter.",
	},
	"description_too_long": {
		code: "description_too_long",
		text: "Deskripsi maksimal 5000 karakter.",
	},
	"house_rules_too_long": {
		code: "house_rules_too_long",
		text: "Peraturan kos maksimal 10.000 karakter.",
	},
	"bank_instructions_too_long": {
		code: "bank_instructions_too_long",
		text: "Instruksi pembayaran maksimal 2000 karakter.",
	},
	"gallery_urls must be an array of strings": {
		code: "invalid_gallery",
		text: "Galeri harus berupa daftar URL.",
	},
	"gallery_urls entries too long": {
		code: "gallery_url_too_long",
		text: "Salah satu URL galeri terlalu panjang.",
	},
	"gallery_urls entries must be https or site-relative URLs": {
		code: "invalid_gallery_url",
		text: "URL galeri harus https atau path situs (diawali /).",
	},
	"faq must be an array of {question, answer} objects": {
		code: "invalid_faq",
		text: "FAQ harus berupa daftar {question, answer}.",
	},
	"faq entries must have question and answer strings": {
		code: "invalid_faq_entry",
		text: "Setiap FAQ harus memiliki pertanyaan dan jawaban berupa teks (maks 500 / 5000 karakter).",
	},
	"facilities_public must be a JSON array": {
		code: "invalid_facilities",
		text: "Fasilitas publik harus berupa daftar.",
	},
	"payment instructions and fee policy are owner only": {
		code: "owner_only_settings",
		text: "Instruksi pembayaran dan kebijakan denda hanya dapat diubah oleh owner.",
	},

	// ---- rooms: types, units, price history ---------------------------
	"name required": {
		code: "name_required",
		text: "Nama wajib diisi.",
	},
	"name too long": {
		code: "name_too_long",
		text: "Nama maksimal 200 karakter.",
	},
	"base_price_idr required": {
		code: "base_price_required",
		text: "Harga dasar wajib diisi.",
	},
	"base_price_idr must be >= 0": {
		code: "invalid_base_price",
		text: "Harga dasar tidak boleh negatif.",
	},
	"capacity must be >= 1": {
		code: "invalid_capacity",
		text: "Kapasitas minimal 1 orang.",
	},
	"size_m2 must be >= 0": {
		code: "invalid_size",
		text: "Luas kamar tidak boleh negatif.",
	},
	"photo_url invalid": {
		code: "invalid_photo_url",
		text: "URL foto harus https atau path situs (diawali /).",
	},
	"effective_from must be YYYY-MM-DD": {
		code: "invalid_effective_date",
		text: "Format tanggal berlaku harus YYYY-MM-DD.",
	},
	"invalid room_type_id": {
		code: "invalid_room_type",
		text: "Tipe kamar tidak valid.",
	},
	"room_type_id not found": {
		code: "room_type_not_found",
		text: "Tipe kamar tidak ditemukan.",
	},
	"invalid room_id": {
		code: "invalid_room",
		text: "Kamar tidak valid.",
	},
	"room_id not found": {
		code: "room_not_found",
		text: "Kamar tidak ditemukan.",
	},
	"invalid floor": {
		code: "invalid_floor",
		text: "Lantai tidak valid.",
	},
	"floor must be >= 1": {
		code: "invalid_floor",
		text: "Lantai minimal 1.",
	},
	"room_number required": {
		code: "room_number_required",
		text: "Nomor kamar wajib diisi.",
	},
	"room_number invalid": {
		code: "invalid_room_number",
		text: "Nomor kamar tidak valid.",
	},
	"nomor kamar sudah ada di lantai ini": {
		code: "room_number_taken",
		text: "Nomor kamar sudah ada di lantai ini.",
	},
	"tipe kamar masih dipakai unit — tidak bisa dihapus": {
		code: "room_type_in_use",
		text: "Tipe kamar masih dipakai unit — tidak bisa dihapus.",
	},
	"kamar masih ada penghuni aktif — tidak bisa dihapus": {
		code: "room_occupied_delete",
		text: "Kamar masih memiliki penghuni aktif — tidak bisa dihapus.",
	},
	"kamar berpenghuni aktif — tipe/lantai/nomor tidak bisa diubah selama sewa aktif": {
		code: "room_occupied_locked",
		text: "Kamar berpenghuni aktif — tipe, lantai, dan nomor tidak bisa diubah selama sewa aktif.",
	},
	"status occupied hanya lewat pembuatan sewa": {
		code: "room_occupied_via_lease",
		text: "Status terisi hanya bisa diubah lewat pembuatan sewa.",
	},
	"tipe kamar tidak aktif": {
		code: "room_type_inactive",
		text: "Tipe kamar tidak aktif.",
	},

	// ---- leases / tenants / profiles -----------------------------------
	"start_date must be YYYY-MM-DD": {
		code: "invalid_start_date",
		text: "Format tanggal mulai harus YYYY-MM-DD.",
	},
	"end_date must be YYYY-MM-DD": {
		code: "invalid_end_date",
		text: "Format tanggal selesai harus YYYY-MM-DD.",
	},
	"end_date must be YYYY-MM-DD on/after start_date": {
		code: "invalid_end_date",
		text: "Tanggal selesai harus sama dengan atau setelah tanggal mulai.",
	},
	"end_date tidak boleh sebelum tanggal mulai sewa": {
		code: "invalid_end_date",
		text: "Tanggal selesai tidak boleh sebelum tanggal mulai sewa.",
	},
	"monthly_rent_idr must be >= 0": {
		code: "invalid_rent",
		text: "Harga sewa bulanan tidak boleh negatif.",
	},
	"deposit_idr must be >= 0": {
		code: "invalid_deposit",
		text: "Deposit tidak boleh negatif.",
	},
	"deposit_refund_idr must be >= 0": {
		code: "invalid_deposit_refund",
		text: "Pengembalian deposit tidak boleh negatif.",
	},
	"deposit_refund_idr hanya boleh saat menutup sewa (status ended/terminated)": {
		code: "deposit_refund_close_only",
		text: "Pengembalian deposit hanya dapat dicatat saat menutup sewa (status ended/terminated).",
	},
	"deposit_refund_idr melebihi saldo deposit": {
		code: "deposit_refund_exceeds",
		text: "Pengembalian deposit melebihi saldo deposit.",
	},
	"pengembalian deposit hanya owner": {
		code: "deposit_refund_owner_only",
		text: "Pengembalian deposit hanya dapat dilakukan oleh owner.",
	},
	"invalid status (use ended/terminated to close a lease)": {
		code: "invalid_status",
		text: "Status tidak valid (gunakan ended/terminated untuk menutup sewa).",
	},
	"invalid lease_id": {
		code: "invalid_lease",
		text: "Sewa tidak valid.",
	},
	"user_id not found": {
		code: "user_not_found",
		text: "Pengguna tidak ditemukan.",
	},
	"user bukan penghuni aktif": {
		code: "user_not_penyewa",
		text: "Pengguna bukan penghuni aktif.",
	},
	"penghuni atau kamar sudah punya sewa aktif": {
		code: "active_lease_exists",
		text: "Penghuni atau kamar sudah memiliki sewa aktif.",
	},
	"sewa sudah ditutup": {
		code: "lease_closed",
		text: "Sewa sudah ditutup.",
	},
	"sewa asal sudah tidak aktif": {
		code: "source_lease_inactive",
		text: "Sewa asal sudah tidak aktif.",
	},
	"sewa yang sudah ditutup tidak bisa diaktifkan lagi": {
		code: "lease_closed",
		text: "Sewa yang sudah ditutup tidak bisa diaktifkan lagi.",
	},
	"tidak ada sewa aktif": {
		code: "no_active_lease",
		text: "Tidak ada sewa aktif.",
	},

	// ---- invoices -----------------------------------------------------
	"period_start must be YYYY-MM-DD": {
		code: "invalid_period_start",
		text: "Format tanggal mulai periode harus YYYY-MM-DD.",
	},
	"period_end must be YYYY-MM-DD on/after period_start": {
		code: "invalid_period_end",
		text: "Tanggal akhir periode harus sama dengan atau setelah tanggal mulai.",
	},
	"due_date must be YYYY-MM-DD": {
		code: "invalid_due_date",
		text: "Format tanggal jatuh tempo harus YYYY-MM-DD.",
	},
	"due_date_offset_days must be 0..28": {
		code: "invalid_due_offset",
		text: "Selisih jatuh tempo harus 0–28 hari.",
	},
	"period too long (max 62 days)": {
		code: "period_too_long",
		text: "Periode tagihan maksimal 62 hari.",
	},
	"invalid invoice_id": {
		code: "invalid_invoice",
		text: "Tagihan tidak valid.",
	},
	"invoice not found": {
		code: "invoice_not_found",
		text: "Tagihan tidak ditemukan.",
	},
	"invoice is void": {
		code: "invoice_void",
		text: "Tagihan sudah dibatalkan (void).",
	},
	"invoice sudah void": {
		code: "invoice_void",
		text: "Tagihan sudah dibatalkan (void).",
	},
	"invoice void tidak bisa diubah": {
		code: "invoice_void_locked",
		text: "Tagihan yang sudah dibatalkan tidak dapat diubah.",
	},
	"status hanya bisa diubah ke void": {
		code: "invoice_status_void_only",
		text: "Status tagihan hanya bisa diubah menjadi void.",
	},
	"void_reason wajib diisi": {
		code: "void_reason_required",
		text: "Alasan void wajib diisi.",
	},
	"invoice yang sudah dibayar tidak bisa divoid — koreksi lewat void pembayaran": {
		code: "invoice_paid_no_void",
		text: "Tagihan yang sudah dibayar tidak dapat divoid — koreksi dilakukan lewat void pembayaran.",
	},
	"invoice paid total is inconsistent": {
		code: "invoice_paid_inconsistent",
		text: "Total pembayaran tagihan tidak konsisten. Hubungi owner.",
	},

	// ---- payments / proofs --------------------------------------------
	"bukti pembayaran belum dikonfigurasi": {
		code: "proof_storage_unconfigured",
		text: "Penyimpanan bukti pembayaran belum dikonfigurasi.",
	},
	"storage unavailable": {
		code: "storage_unavailable",
		text: "Penyimpanan berkas sedang tidak tersedia. Coba lagi sebentar.",
	},
	"file field required": {
		code: "file_required",
		text: "Pilih berkas terlebih dahulu.",
	},
	"file empty": {
		code: "file_empty",
		text: "Berkas kosong.",
	},
	"file too large (max 5MB)": {
		code: "file_too_large",
		text: "Ukuran berkas melebihi 5 MB.",
	},
	"tipe file tidak didukung (jpg/png/webp/pdf)": {
		code: "unsupported_file_type",
		text: "Tipe berkas tidak didukung (gunakan JPG, PNG, WEBP, atau PDF).",
	},
	"invalid proof_document_id": {
		code: "invalid_proof",
		text: "Dokumen bukti pembayaran tidak valid.",
	},
	"proof_document_id invalid": {
		code: "invalid_proof",
		text: "Dokumen bukti pembayaran tidak valid.",
	},
	"proof_document_id required for claims": {
		code: "proof_required",
		text: "Bukti pembayaran wajib diunggah.",
	},
	"photo_document_id bukan milik Anda": {
		code: "photo_not_owned",
		text: "Foto bukan milik Anda.",
	},
	"photo_document_id tidak ditemukan": {
		code: "photo_not_found",
		text: "Dokumen foto tidak ditemukan.",
	},
	"invalid photo_document_id": {
		code: "invalid_photo_document",
		text: "Dokumen foto tidak valid.",
	},
	"amount_idr must be > 0": {
		code: "invalid_amount",
		text: "Nominal harus lebih dari 0.",
	},
	"amount_idr terlalu besar": {
		code: "amount_too_large",
		text: "Nominal terlalu besar.",
	},
	"amount exceeds remaining balance": {
		code: "amount_exceeds_remaining",
		text: "Nominal melebihi sisa tagihan.",
	},
	"invalid method": {
		code: "invalid_method",
		text: "Metode pembayaran tidak valid.",
	},
	"invalid method filter": {
		code: "invalid_method_filter",
		text: "Filter metode pembayaran tidak valid.",
	},
	"payment is not pending": {
		code: "payment_not_pending",
		text: "Pembayaran tidak dalam status menunggu.",
	},
	"payment is not confirmed": {
		code: "payment_not_confirmed",
		text: "Pembayaran belum dikonfirmasi.",
	},
	"reason required (max 1000 chars)": {
		code: "reason_required",
		text: "Alasan wajib diisi (maksimal 1000 karakter).",
	},
	"reason too long": {
		code: "reason_too_long",
		text: "Alasan terlalu panjang.",
	},
	"reason required for void": {
		code: "void_reason_required",
		text: "Alasan void wajib diisi.",
	},
	"receipt only for confirmed payments": {
		code: "receipt_not_confirmed",
		text: "Kwitansi hanya tersedia untuk pembayaran yang sudah dikonfirmasi.",
	},
	"idempotency key already used for a different payment": {
		code: "idempotency_conflict",
		text: "Kunci idempotensi sudah dipakai untuk pembayaran lain.",
	},
	"idempotency_key required": {
		code: "idempotency_required",
		text: "Kunci idempotensi wajib disertakan. Muat ulang halaman lalu coba lagi.",
	},
	"idempotency_key invalid": {
		code: "idempotency_invalid",
		text: "Kunci idempotensi terlalu panjang (maksimal 128 karakter).",
	},

	// ---- moves --------------------------------------------------------
	"invalid to_room_id": {
		code: "invalid_to_room",
		text: "Kamar tujuan tidak valid.",
	},
	"to_room_id not found": {
		code: "target_room_not_found",
		text: "Kamar tujuan tidak ditemukan.",
	},
	"requested_start must be YYYY-MM-DD": {
		code: "invalid_requested_start",
		text: "Format tanggal mulai pindah harus YYYY-MM-DD.",
	},
	"requested_start harus setelah tanggal mulai sewa saat ini": {
		code: "move_start_invalid",
		text: "Tanggal pindah harus setelah tanggal mulai sewa saat ini.",
	},
	"requested_start tidak boleh di masa lalu": {
		code: "move_start_past",
		text: "Tanggal mulai pindah tidak boleh di masa lalu.",
	},
	"tanggal pindah harus setelah sewa saat ini dimulai": {
		code: "move_date_invalid",
		text: "Tanggal pindah harus setelah sewa saat ini dimulai.",
	},
	"tanggal mulai pindah sudah lewat — minta penghuni mengajukan tanggal baru": {
		code: "move_start_passed",
		text: "Tanggal mulai pindah sudah lewat — minta penghuni mengajukan tanggal baru.",
	},
	"kamar tujuan sama dengan kamar saat ini": {
		code: "move_same_room",
		text: "Kamar tujuan sama dengan kamar saat ini.",
	},
	"kamar tujuan tidak kosong": {
		code: "move_target_occupied",
		text: "Kamar tujuan tidak kosong.",
	},
	"kamar tidak kosong": {
		code: "room_not_vacant",
		text: "Kamar tidak kosong.",
	},
	"tipe kamar tujuan tidak aktif": {
		code: "target_room_type_inactive",
		text: "Tipe kamar tujuan tidak aktif.",
	},
	"masih ada permintaan pindah yang terbuka untuk sewa ini": {
		code: "move_already_open",
		text: "Masih ada permintaan pindah yang terbuka untuk sewa ini.",
	},
	"permintaan pindah sudah diproses": {
		code: "move_already_decided",
		text: "Permintaan pindah sudah diproses.",
	},

	// ---- tickets / complaints -----------------------------------------
	"type must be complaint or maintenance": {
		code: "invalid_ticket_type",
		text: "Jenis tiket harus keluhan atau perbaikan.",
	},
	"title/body/category invalid": {
		code: "invalid_ticket_fields",
		text: "Judul, isi, atau kategori tiket tidak valid.",
	},
	"title invalid": {
		code: "invalid_title",
		text: "Judul tidak valid.",
	},
	"body too long": {
		code: "body_too_long",
		text: "Isi terlalu panjang.",
	},
	"body required (max 5000 chars)": {
		code: "body_required",
		text: "Isi wajib diisi (maksimal 5000 karakter).",
	},
	"invalid priority": {
		code: "invalid_priority",
		text: "Prioritas tidak valid.",
	},
	"invalid camera_id": {
		code: "invalid_camera",
		text: "Kamera tidak valid.",
	},
	"camera_id tidak ditemukan": {
		code: "camera_not_found",
		text: "Kamera tidak ditemukan.",
	},
	"invalid assigned_to": {
		code: "invalid_assignee",
		text: "Petugas yang ditugaskan tidak valid.",
	},
	"assigned_to tidak ditemukan": {
		code: "assigned_to_not_found",
		text: "Petugas yang ditugaskan tidak ditemukan.",
	},
	"assigned_to harus staff aktif": {
		code: "assigned_to_invalid_staff",
		text: "Petugas yang ditugaskan harus staf aktif.",
	},
	"invalid type filter": {
		code: "invalid_type_filter",
		text: "Filter jenis tiket tidak valid.",
	},
	"internal notes are staff only": {
		code: "internal_notes_staff_only",
		text: "Catatan internal hanya untuk staf.",
	},
	"tiket hanya bisa ditutup setelah selesai dikerjakan": {
		code: "ticket_close_requires_resolved",
		text: "Tiket hanya bisa ditutup setelah selesai dikerjakan.",
	},
	"tiket sudah ditutup — balasan tidak bisa ditambahkan": {
		code: "ticket_closed",
		text: "Tiket sudah ditutup — balasan tidak bisa ditambahkan.",
	},
	"penyewa hanya bisa menutup tiket yang sudah selesai": {
		code: "ticket_close_resolved_only",
		text: "Penghuni hanya bisa menutup tiket yang sudah selesai.",
	},

	// ---- announcements --------------------------------------------------
	"title required (max 300 chars)": {
		code: "title_required",
		text: "Judul wajib diisi (maksimal 300 karakter).",
	},
	"audience must be all or floor": {
		code: "invalid_audience",
		text: "Audiens pengumuman harus semua penghuni atau per lantai.",
	},
	"floor required when audience=floor": {
		code: "floor_required",
		text: "Lantai wajib diisi untuk pengumuman per lantai.",
	},
	"published_at must be RFC3339": {
		code: "invalid_published_at",
		text: "Format waktu terbit tidak valid.",
	},
	"expires_at must be RFC3339": {
		code: "invalid_expires_at",
		text: "Format waktu kedaluwarsa tidak valid.",
	},
	"expires_at harus setelah published_at": {
		code: "invalid_expiry",
		text: "Waktu kedaluwarsa harus setelah waktu terbit.",
	},

	// ---- cameras --------------------------------------------------------
	"label required": {
		code: "label_required",
		text: "Label kamera wajib diisi.",
	},
	"label invalid": {
		code: "invalid_label",
		text: "Label kamera tidak valid.",
	},
	"status must be online/offline/maintenance": {
		code: "invalid_camera_status",
		text: "Status kamera harus online, offline, atau maintenance.",
	},
	"note too long": {
		code: "note_too_long",
		text: "Catatan terlalu panjang.",
	},
	"notes too long": {
		code: "notes_too_long",
		text: "Catatan terlalu panjang.",
	},

	// ---- leads ----------------------------------------------------------
	"name and valid whatsapp required": {
		code: "lead_contact_required",
		text: "Nama dan nomor WhatsApp yang valid wajib diisi.",
	},
	"floor_pref must be >= 1": {
		code: "invalid_floor_pref",
		text: "Preferensi lantai minimal 1.",
	},
	"budget_idr must be >= 0": {
		code: "invalid_budget",
		text: "Anggaran tidak boleh negatif.",
	},
	"move_in_date must be YYYY-MM-DD": {
		code: "invalid_move_in_date",
		text: "Format tanggal pindah masuk harus YYYY-MM-DD.",
	},
	"converted_user_id must be a penyewa of this kos": {
		code: "invalid_converted_user",
		text: "Penghuni yang dipilih harus penyewa kos ini.",
	},

	// ---- closings -------------------------------------------------------
	"closing_date must be YYYY-MM-DD": {
		code: "invalid_closing_date",
		text: "Format tanggal penutupan harus YYYY-MM-DD.",
	},
	"closing_date tidak boleh di masa depan": {
		code: "closing_future_date",
		text: "Tanggal penutupan tidak boleh di masa depan.",
	},
	"closing for this date already exists": {
		code: "closing_exists",
		text: "Penutupan kas untuk tanggal ini sudah ada.",
	},
	"counted_cash_idr must be >= 0": {
		code: "invalid_counted_cash",
		text: "Uang tunai yang dihitung tidak boleh negatif.",
	},
	"counted_cash_idr/note invalid": {
		code: "invalid_counting",
		text: "Nominal uang tunai atau catatan tidak valid.",
	},
	"invalid from date": {
		code: "invalid_from_date",
		text: "Tanggal awal tidak valid.",
	},
	"invalid to date": {
		code: "invalid_to_date",
		text: "Tanggal akhir tidak valid.",
	},
	"only the submitter or an owner may edit this closing": {
		code: "closing_edit_forbidden",
		text: "Hanya pembuat atau owner yang dapat mengubah penutupan ini.",
	},

	// ---- reminders -------------------------------------------------------
	"run pengingat sudah berjalan — coba lagi sebentar": {
		code: "reminder_run_in_progress",
		text: "Proses pengingat sedang berjalan — coba lagi sebentar.",
	},
}

// Parameterised keys: a few validators append runtime state (status
// transitions). They still get a stable code and Indonesian wrapper.
const (
	prefixTicketTransition = "transisi status tidak diizinkan: "
	prefixRoomTransition   = "transisi status kamar tidak diizinkan: "
)

// lookupError resolves a handler key to its code + Indonesian text.
func lookupError(key string) (errorEntry, bool) {
	if e, ok := errorCatalog[key]; ok {
		return e, true
	}
	if suffix, ok := strings.CutPrefix(key, prefixTicketTransition); ok {
		return errorEntry{"invalid_status_transition", "Perubahan status tiket tidak diizinkan (" + strings.TrimSpace(suffix) + ")."}, true
	}
	if suffix, ok := strings.CutPrefix(key, prefixRoomTransition); ok {
		return errorEntry{"invalid_status_transition", "Perubahan status kamar tidak diizinkan (" + strings.TrimSpace(suffix) + ")."}, true
	}
	return errorEntry{}, false
}

// WriteJSONError writes the catalogued dblessing error envelope.
// Unknown keys are logged and passed through verbatim (with code
// "error") so a missed translation never hides a bug or corrupts a
// response; TestErrorCatalog_Complete keeps that path unreachable in
// production.
func WriteJSONError(w http.ResponseWriter, status int, key string) {
	entry, ok := lookupError(key)
	if !ok {
		slog.Error("dblessing: uncatalogued error key", "key", key, "status", status)
		entry = errorEntry{code: "error", text: key}
	}
	records.WriteJSON(w, status, ErrorBody{Error: entry.text, Code: entry.code})
}
