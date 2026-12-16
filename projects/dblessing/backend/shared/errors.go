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
	"internal":                               {"internal_error", "Terjadi kesalahan pada server. Coba lagi beberapa saat lagi."},
	"identity not resolved":                  {"identity_unresolved", "Identitas pengguna tidak dikenali. Silakan masuk kembali."},
	"auth unavailable":                       {"auth_unavailable", "Layanan autentikasi sedang tidak tersedia. Coba lagi sebentar."},
	"password change required":               {"password_change_required", "Anda harus mengganti sandi terlebih dahulu sebelum melanjutkan."},
	"staff session required":                 {"staff_required", "Aksi ini hanya dapat dilakukan oleh staf."},
	"owner session required":                 {"owner_required", "Aksi ini hanya dapat dilakukan oleh owner."},
	"penyewa session required":               {"penyewa_required", "Aksi ini hanya dapat dilakukan oleh penghuni."},
	"user session required":                  {"user_session_required", "Sesi pengguna diperlukan. Silakan masuk kembali."},
	"forbidden for this role":                {"forbidden_role", "Anda tidak memiliki izin untuk aksi ini."},
	"recent authentication required":         {"recent_auth_required", "Sesi login sudah lebih dari 15 menit. Keluar lalu masuk kembali untuk aksi ini."},
	"too many MFA attempts; try again later": {"mfa_too_many_attempts", "Terlalu banyak percobaan MFA. Coba lagi beberapa menit lagi."},
	"MFA code invalid or required":           {"mfa_code_invalid", "Kode MFA tidak valid atau belum diisi."},
	"current password required or invalid":   {"current_password_invalid", "Sandi saat ini wajib diisi dan harus benar."},
	"can only modify your own account":       {"self_only", "Anda hanya dapat mengubah akun Anda sendiri."},
	"field not allowed for your role":        {"field_not_allowed", "Kolom tersebut tidak diizinkan untuk peran Anda."},
	"invalid json":                           {"invalid_json", "Format data tidak valid."},
	"invalid multipart form":                 {"invalid_form", "Formulir unggahan tidak valid."},

	// ---- pages / filters / generic lookups ----------------------------
	"invalid limit":         {"invalid_limit", "Batas jumlah data tidak valid."},
	"invalid offset":        {"invalid_offset", "Offset data tidak valid."},
	"q too long":            {"query_too_long", "Kata pencarian terlalu panjang."},
	"not found":             {"not_found", "Data tidak ditemukan."},
	"no fields to update":   {"no_fields", "Tidak ada perubahan untuk disimpan."},
	"field too long":        {"field_too_long", "Isian terlalu panjang."},
	"invalid status":        {"invalid_status", "Status tidak valid."},
	"invalid status filter": {"invalid_status_filter", "Filter status tidak valid."},
	"invalid user id":       {"invalid_user", "Pengguna tidak valid."},
	"invalid user_id":       {"invalid_user", "Pengguna tidak valid."},

	// ---- users --------------------------------------------------------
	"only penyewa accounts can be created here; pegawai goes through /v1/auth/register": {"penyewa_only_creation", "Hanya akun penghuni yang dapat dibuat di sini; akun pegawai dibuat lewat menu pengguna."},
	"email invalid":                                                    {"invalid_email", "Format email tidak valid."},
	"email already registered":                                         {"email_taken", "Email sudah terdaftar. Gunakan email lain."},
	"password must be at least 8 characters":                           {"password_too_short", "Sandi minimal 8 karakter."},
	"password must be at most 72 bytes":                                {"password_too_long", "Sandi maksimal 72 byte."},
	"full_name required":                                               {"full_name_required", "Nama lengkap wajib diisi."},
	"full_name invalid":                                                {"invalid_full_name", "Nama lengkap tidak valid."},
	"phone too long":                                                   {"phone_too_long", "Nomor telepon terlalu panjang."},
	"invalid role filter":                                              {"invalid_role_filter", "Filter peran tidak valid."},
	"role changes are not supported here":                              {"role_change_unsupported", "Perubahan peran tidak didukung di sini."},
	"cannot deactivate your own account":                               {"self_deactivate_forbidden", "Anda tidak dapat menonaktifkan akun Anda sendiri."},
	"cannot disable password login on your own account":                {"self_password_disable_forbidden", "Anda tidak dapat menonaktifkan login sandi pada akun Anda sendiri."},
	"cannot deactivate the last active owner":                          {"last_owner", "Tidak dapat menonaktifkan owner aktif terakhir."},
	"cannot disable password login on the last password-capable owner": {"last_password_owner", "Tidak dapat menonaktifkan login sandi pada owner terakhir yang memiliki sandi."},
	"updated but session revocation failed; retry the change":          {"session_revocation_failed", "Perubahan tersimpan tetapi sesi gagal dicabut. Ulangi perubahan sekali lagi."},

	// ---- settings -----------------------------------------------------
	"late_fee_grace_days must be >= 0":                         {"invalid_late_fee_grace", "Masa tenggang denda tidak boleh negatif."},
	"late_fee_amount_idr must be >= 0":                         {"invalid_late_fee_amount", "Nominal denda tidak boleh negatif."},
	"late_fee_percent must be between 0 and 100":               {"invalid_late_fee_percent", "Persentase denda harus antara 0 dan 100."},
	"whatsapp invalid":                                         {"invalid_whatsapp", "Nomor WhatsApp tidak valid."},
	"hero_image_url_invalid":                                   {"hero_image_url_invalid", "URL gambar hero harus https atau path situs (diawali /)."},
	"qris_image_url_invalid":                                   {"qris_image_url_invalid", "URL gambar QRIS harus https atau path situs (diawali /)."},
	"kos_name_too_long":                                        {"kos_name_too_long", "Nama kos maksimal 200 karakter."},
	"tagline_too_long":                                         {"tagline_too_long", "Tagline maksimal 300 karakter."},
	"address_too_long":                                         {"address_too_long", "Alamat maksimal 500 karakter."},
	"maps_query_too_long":                                      {"maps_query_too_long", "Kata kunci peta maksimal 500 karakter."},
	"description_too_long":                                     {"description_too_long", "Deskripsi maksimal 5000 karakter."},
	"house_rules_too_long":                                     {"house_rules_too_long", "Peraturan kos maksimal 10.000 karakter."},
	"bank_instructions_too_long":                               {"bank_instructions_too_long", "Instruksi pembayaran maksimal 2000 karakter."},
	"gallery_urls must be an array of strings":                 {"invalid_gallery", "Galeri harus berupa daftar URL."},
	"gallery_urls entries too long":                            {"gallery_url_too_long", "Salah satu URL galeri terlalu panjang."},
	"gallery_urls entries must be https or site-relative URLs": {"invalid_gallery_url", "URL galeri harus https atau path situs (diawali /)."},
	"faq must be an array of {question, answer} objects":       {"invalid_faq", "FAQ harus berupa daftar {question, answer}."},
	"faq entries must have question and answer strings":        {"invalid_faq_entry", "Setiap FAQ harus memiliki pertanyaan dan jawaban berupa teks (maks 500 / 5000 karakter)."},
	"facilities_public must be a JSON array":                   {"invalid_facilities", "Fasilitas publik harus berupa daftar."},
	"payment instructions and fee policy are owner only":       {"owner_only_settings", "Instruksi pembayaran dan kebijakan denda hanya dapat diubah oleh owner."},

	// ---- rooms: types, units, price history ---------------------------
	"name required":                       {"name_required", "Nama wajib diisi."},
	"name too long":                       {"name_too_long", "Nama maksimal 200 karakter."},
	"base_price_idr required":             {"base_price_required", "Harga dasar wajib diisi."},
	"base_price_idr must be >= 0":         {"invalid_base_price", "Harga dasar tidak boleh negatif."},
	"capacity must be >= 1":               {"invalid_capacity", "Kapasitas minimal 1 orang."},
	"size_m2 must be >= 0":                {"invalid_size", "Luas kamar tidak boleh negatif."},
	"photo_url invalid":                   {"invalid_photo_url", "URL foto harus https atau path situs (diawali /)."},
	"effective_from must be YYYY-MM-DD":   {"invalid_effective_date", "Format tanggal berlaku harus YYYY-MM-DD."},
	"invalid room_type_id":                {"invalid_room_type", "Tipe kamar tidak valid."},
	"room_type_id not found":              {"room_type_not_found", "Tipe kamar tidak ditemukan."},
	"invalid room_id":                     {"invalid_room", "Kamar tidak valid."},
	"room_id not found":                   {"room_not_found", "Kamar tidak ditemukan."},
	"invalid floor":                       {"invalid_floor", "Lantai tidak valid."},
	"floor must be >= 1":                  {"invalid_floor", "Lantai minimal 1."},
	"room_number required":                {"room_number_required", "Nomor kamar wajib diisi."},
	"room_number invalid":                 {"invalid_room_number", "Nomor kamar tidak valid."},
	"nomor kamar sudah ada di lantai ini": {"room_number_taken", "Nomor kamar sudah ada di lantai ini."},
	"tipe kamar masih dipakai unit — tidak bisa dihapus":                              {"room_type_in_use", "Tipe kamar masih dipakai unit — tidak bisa dihapus."},
	"kamar masih ada penghuni aktif — tidak bisa dihapus":                             {"room_occupied_delete", "Kamar masih memiliki penghuni aktif — tidak bisa dihapus."},
	"kamar berpenghuni aktif — tipe/lantai/nomor tidak bisa diubah selama sewa aktif": {"room_occupied_locked", "Kamar berpenghuni aktif — tipe, lantai, dan nomor tidak bisa diubah selama sewa aktif."},
	"status occupied hanya lewat pembuatan sewa":                                      {"room_occupied_via_lease", "Status terisi hanya bisa diubah lewat pembuatan sewa."},
	"tipe kamar tidak aktif":                                                          {"room_type_inactive", "Tipe kamar tidak aktif."},

	// ---- leases / tenants / profiles -----------------------------------
	"start_date must be YYYY-MM-DD":                                              {"invalid_start_date", "Format tanggal mulai harus YYYY-MM-DD."},
	"end_date must be YYYY-MM-DD":                                                {"invalid_end_date", "Format tanggal selesai harus YYYY-MM-DD."},
	"end_date must be YYYY-MM-DD on/after start_date":                            {"invalid_end_date", "Tanggal selesai harus sama dengan atau setelah tanggal mulai."},
	"end_date tidak boleh sebelum tanggal mulai sewa":                            {"invalid_end_date", "Tanggal selesai tidak boleh sebelum tanggal mulai sewa."},
	"monthly_rent_idr must be >= 0":                                              {"invalid_rent", "Harga sewa bulanan tidak boleh negatif."},
	"deposit_idr must be >= 0":                                                   {"invalid_deposit", "Deposit tidak boleh negatif."},
	"deposit_refund_idr must be >= 0":                                            {"invalid_deposit_refund", "Pengembalian deposit tidak boleh negatif."},
	"deposit_refund_idr hanya boleh saat menutup sewa (status ended/terminated)": {"deposit_refund_close_only", "Pengembalian deposit hanya dapat dicatat saat menutup sewa (status ended/terminated)."},
	"deposit_refund_idr melebihi saldo deposit":                                  {"deposit_refund_exceeds", "Pengembalian deposit melebihi saldo deposit."},
	"pengembalian deposit hanya owner":                                           {"deposit_refund_owner_only", "Pengembalian deposit hanya dapat dilakukan oleh owner."},
	"invalid status (use ended/terminated to close a lease)":                     {"invalid_status", "Status tidak valid (gunakan ended/terminated untuk menutup sewa)."},
	"invalid lease_id":                                                           {"invalid_lease", "Sewa tidak valid."},
	"user_id not found":                                                          {"user_not_found", "Pengguna tidak ditemukan."},
	"user bukan penghuni aktif":                                                  {"user_not_penyewa", "Pengguna bukan penghuni aktif."},
	"penghuni atau kamar sudah punya sewa aktif":                                 {"active_lease_exists", "Penghuni atau kamar sudah memiliki sewa aktif."},
	"sewa sudah ditutup":                                                         {"lease_closed", "Sewa sudah ditutup."},
	"sewa asal sudah tidak aktif":                                                {"source_lease_inactive", "Sewa asal sudah tidak aktif."},
	"sewa yang sudah ditutup tidak bisa diaktifkan lagi":                         {"lease_closed", "Sewa yang sudah ditutup tidak bisa diaktifkan lagi."},
	"tidak ada sewa aktif":                                                       {"no_active_lease", "Tidak ada sewa aktif."},

	// ---- invoices -----------------------------------------------------
	"period_start must be YYYY-MM-DD":                     {"invalid_period_start", "Format tanggal mulai periode harus YYYY-MM-DD."},
	"period_end must be YYYY-MM-DD on/after period_start": {"invalid_period_end", "Tanggal akhir periode harus sama dengan atau setelah tanggal mulai."},
	"due_date must be YYYY-MM-DD":                         {"invalid_due_date", "Format tanggal jatuh tempo harus YYYY-MM-DD."},
	"due_date_offset_days must be 0..28":                  {"invalid_due_offset", "Selisih jatuh tempo harus 0–28 hari."},
	"period too long (max 62 days)":                       {"period_too_long", "Periode tagihan maksimal 62 hari."},
	"invalid invoice_id":                                  {"invalid_invoice", "Tagihan tidak valid."},
	"invoice not found":                                   {"invoice_not_found", "Tagihan tidak ditemukan."},
	"invoice is void":                                     {"invoice_void", "Tagihan sudah dibatalkan (void)."},
	"invoice sudah void":                                  {"invoice_void", "Tagihan sudah dibatalkan (void)."},
	"invoice void tidak bisa diubah":                      {"invoice_void_locked", "Tagihan yang sudah dibatalkan tidak dapat diubah."},
	"status hanya bisa diubah ke void":                    {"invoice_status_void_only", "Status tagihan hanya bisa diubah menjadi void."},
	"void_reason wajib diisi":                             {"void_reason_required", "Alasan void wajib diisi."},
	"invoice yang sudah dibayar tidak bisa divoid — koreksi lewat void pembayaran": {"invoice_paid_no_void", "Tagihan yang sudah dibayar tidak dapat divoid — koreksi dilakukan lewat void pembayaran."},
	"invoice paid total is inconsistent":                                           {"invoice_paid_inconsistent", "Total pembayaran tagihan tidak konsisten. Hubungi owner."},

	// ---- payments / proofs --------------------------------------------
	"bukti pembayaran belum dikonfigurasi":                 {"proof_storage_unconfigured", "Penyimpanan bukti pembayaran belum dikonfigurasi."},
	"storage unavailable":                                  {"storage_unavailable", "Penyimpanan berkas sedang tidak tersedia. Coba lagi sebentar."},
	"file field required":                                  {"file_required", "Pilih berkas terlebih dahulu."},
	"file empty":                                           {"file_empty", "Berkas kosong."},
	"file too large (max 5MB)":                             {"file_too_large", "Ukuran berkas melebihi 5 MB."},
	"tipe file tidak didukung (jpg/png/webp/pdf)":          {"unsupported_file_type", "Tipe berkas tidak didukung (gunakan JPG, PNG, WEBP, atau PDF)."},
	"invalid proof_document_id":                            {"invalid_proof", "Dokumen bukti pembayaran tidak valid."},
	"proof_document_id invalid":                            {"invalid_proof", "Dokumen bukti pembayaran tidak valid."},
	"proof_document_id required for claims":                {"proof_required", "Bukti pembayaran wajib diunggah."},
	"photo_document_id bukan milik Anda":                   {"photo_not_owned", "Foto bukan milik Anda."},
	"photo_document_id tidak ditemukan":                    {"photo_not_found", "Dokumen foto tidak ditemukan."},
	"invalid photo_document_id":                            {"invalid_photo_document", "Dokumen foto tidak valid."},
	"amount_idr must be > 0":                               {"invalid_amount", "Nominal harus lebih dari 0."},
	"amount_idr terlalu besar":                             {"amount_too_large", "Nominal terlalu besar."},
	"amount exceeds remaining balance":                     {"amount_exceeds_remaining", "Nominal melebihi sisa tagihan."},
	"invalid method":                                       {"invalid_method", "Metode pembayaran tidak valid."},
	"invalid method filter":                                {"invalid_method_filter", "Filter metode pembayaran tidak valid."},
	"payment is not pending":                               {"payment_not_pending", "Pembayaran tidak dalam status menunggu."},
	"payment is not confirmed":                             {"payment_not_confirmed", "Pembayaran belum dikonfirmasi."},
	"reason required (max 1000 chars)":                     {"reason_required", "Alasan wajib diisi (maksimal 1000 karakter)."},
	"reason too long":                                      {"reason_too_long", "Alasan terlalu panjang."},
	"reason required for void":                             {"void_reason_required", "Alasan void wajib diisi."},
	"receipt only for confirmed payments":                  {"receipt_not_confirmed", "Kwitansi hanya tersedia untuk pembayaran yang sudah dikonfirmasi."},
	"idempotency key already used for a different payment": {"idempotency_conflict", "Kunci idempotensi sudah dipakai untuk pembayaran lain."},
	"idempotency_key required":                             {"idempotency_required", "Kunci idempotensi wajib disertakan. Muat ulang halaman lalu coba lagi."},
	"idempotency_key invalid":                              {"idempotency_invalid", "Kunci idempotensi terlalu panjang (maksimal 128 karakter)."},

	// ---- moves --------------------------------------------------------
	"invalid to_room_id":                                                        {"invalid_to_room", "Kamar tujuan tidak valid."},
	"to_room_id not found":                                                      {"target_room_not_found", "Kamar tujuan tidak ditemukan."},
	"requested_start must be YYYY-MM-DD":                                        {"invalid_requested_start", "Format tanggal mulai pindah harus YYYY-MM-DD."},
	"requested_start harus setelah tanggal mulai sewa saat ini":                 {"move_start_invalid", "Tanggal pindah harus setelah tanggal mulai sewa saat ini."},
	"requested_start tidak boleh di masa lalu":                                  {"move_start_past", "Tanggal mulai pindah tidak boleh di masa lalu."},
	"tanggal pindah harus setelah sewa saat ini dimulai":                        {"move_date_invalid", "Tanggal pindah harus setelah sewa saat ini dimulai."},
	"tanggal mulai pindah sudah lewat — minta penghuni mengajukan tanggal baru": {"move_start_passed", "Tanggal mulai pindah sudah lewat — minta penghuni mengajukan tanggal baru."},
	"kamar tujuan sama dengan kamar saat ini":                                   {"move_same_room", "Kamar tujuan sama dengan kamar saat ini."},
	"kamar tujuan tidak kosong":                                                 {"move_target_occupied", "Kamar tujuan tidak kosong."},
	"kamar tidak kosong":                                                        {"room_not_vacant", "Kamar tidak kosong."},
	"tipe kamar tujuan tidak aktif":                                             {"target_room_type_inactive", "Tipe kamar tujuan tidak aktif."},
	"masih ada permintaan pindah yang terbuka untuk sewa ini":                   {"move_already_open", "Masih ada permintaan pindah yang terbuka untuk sewa ini."},
	"permintaan pindah sudah diproses":                                          {"move_already_decided", "Permintaan pindah sudah diproses."},

	// ---- tickets / complaints -----------------------------------------
	"type must be complaint or maintenance":                {"invalid_ticket_type", "Jenis tiket harus keluhan atau perbaikan."},
	"title/body/category invalid":                          {"invalid_ticket_fields", "Judul, isi, atau kategori tiket tidak valid."},
	"title invalid":                                        {"invalid_title", "Judul tidak valid."},
	"body too long":                                        {"body_too_long", "Isi terlalu panjang."},
	"body required (max 5000 chars)":                       {"body_required", "Isi wajib diisi (maksimal 5000 karakter)."},
	"invalid priority":                                     {"invalid_priority", "Prioritas tidak valid."},
	"invalid camera_id":                                    {"invalid_camera", "Kamera tidak valid."},
	"camera_id tidak ditemukan":                            {"camera_not_found", "Kamera tidak ditemukan."},
	"invalid assigned_to":                                  {"invalid_assignee", "Petugas yang ditugaskan tidak valid."},
	"assigned_to tidak ditemukan":                          {"assigned_to_not_found", "Petugas yang ditugaskan tidak ditemukan."},
	"assigned_to harus staff aktif":                        {"assigned_to_invalid_staff", "Petugas yang ditugaskan harus staf aktif."},
	"invalid type filter":                                  {"invalid_type_filter", "Filter jenis tiket tidak valid."},
	"internal notes are staff only":                        {"internal_notes_staff_only", "Catatan internal hanya untuk staf."},
	"tiket hanya bisa ditutup setelah selesai dikerjakan":  {"ticket_close_requires_resolved", "Tiket hanya bisa ditutup setelah selesai dikerjakan."},
	"tiket sudah ditutup — balasan tidak bisa ditambahkan": {"ticket_closed", "Tiket sudah ditutup — balasan tidak bisa ditambahkan."},
	"penyewa hanya bisa menutup tiket yang sudah selesai":  {"ticket_close_resolved_only", "Penghuni hanya bisa menutup tiket yang sudah selesai."},

	// ---- announcements --------------------------------------------------
	"title required (max 300 chars)":        {"title_required", "Judul wajib diisi (maksimal 300 karakter)."},
	"audience must be all or floor":         {"invalid_audience", "Audiens pengumuman harus semua penghuni atau per lantai."},
	"floor required when audience=floor":    {"floor_required", "Lantai wajib diisi untuk pengumuman per lantai."},
	"published_at must be RFC3339":          {"invalid_published_at", "Format waktu terbit tidak valid."},
	"expires_at must be RFC3339":            {"invalid_expires_at", "Format waktu kedaluwarsa tidak valid."},
	"expires_at harus setelah published_at": {"invalid_expiry", "Waktu kedaluwarsa harus setelah waktu terbit."},

	// ---- cameras --------------------------------------------------------
	"label required": {"label_required", "Label kamera wajib diisi."},
	"label invalid":  {"invalid_label", "Label kamera tidak valid."},
	"status must be online/offline/maintenance": {"invalid_camera_status", "Status kamera harus online, offline, atau maintenance."},
	"note too long":  {"note_too_long", "Catatan terlalu panjang."},
	"notes too long": {"notes_too_long", "Catatan terlalu panjang."},

	// ---- leads ----------------------------------------------------------
	"name and valid whatsapp required":                {"lead_contact_required", "Nama dan nomor WhatsApp yang valid wajib diisi."},
	"floor_pref must be >= 1":                         {"invalid_floor_pref", "Preferensi lantai minimal 1."},
	"budget_idr must be >= 0":                         {"invalid_budget", "Anggaran tidak boleh negatif."},
	"move_in_date must be YYYY-MM-DD":                 {"invalid_move_in_date", "Format tanggal pindah masuk harus YYYY-MM-DD."},
	"converted_user_id must be a penyewa of this kos": {"invalid_converted_user", "Penghuni yang dipilih harus penyewa kos ini."},

	// ---- closings -------------------------------------------------------
	"closing_date must be YYYY-MM-DD":                      {"invalid_closing_date", "Format tanggal penutupan harus YYYY-MM-DD."},
	"closing_date tidak boleh di masa depan":               {"closing_future_date", "Tanggal penutupan tidak boleh di masa depan."},
	"closing for this date already exists":                 {"closing_exists", "Penutupan kas untuk tanggal ini sudah ada."},
	"counted_cash_idr must be >= 0":                        {"invalid_counted_cash", "Uang tunai yang dihitung tidak boleh negatif."},
	"counted_cash_idr/note invalid":                        {"invalid_counting", "Nominal uang tunai atau catatan tidak valid."},
	"invalid from date":                                    {"invalid_from_date", "Tanggal awal tidak valid."},
	"invalid to date":                                      {"invalid_to_date", "Tanggal akhir tidak valid."},
	"only the submitter or an owner may edit this closing": {"closing_edit_forbidden", "Hanya pembuat atau owner yang dapat mengubah penutupan ini."},

	// ---- reminders -------------------------------------------------------
	"run pengingat sudah berjalan — coba lagi sebentar": {"reminder_run_in_progress", "Proses pengingat sedang berjalan — coba lagi sebentar."},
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
