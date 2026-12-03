# Rotasi merchant invoice platform

Invoice baru menyimpan kredensial API dan verifikasi platform sebagai satu snapshot terenkripsi AES-GCM. AAD mengikat snapshot ke `store_id` dan ID invoice. Snapshot hanya berada di server, tidak masuk respons API atau audit payload. Environment disimpan di dalam ciphertext.

Retry charge, GET Status, dan callback memakai snapshot invoice. Rotasi konfigurasi aktif hanya memengaruhi invoice baru. Secret lama tetap harus berlaku pada provider sampai invoice terkait selesai; enkripsi tidak membuat key yang dicabut menjadi valid kembali. Pertahankan juga encryption key yang diperlukan untuk membaca invoice historis.

Migrasi 087 bersifat aditif. Invoice sebelum migrasi tidak diisi otomatis dengan key saat ini karena provenance merchant tidak diketahui. Sinkronisasi dan callback invoice tanpa snapshot gagal tertutup untuk rekonsiliasi operasional. Selesaikan invoice lama atau cocokkan akun asal sebelum rotasi. Jangan menetapkan kredensial baru ke invoice lama tanpa bukti.

Rollback aplikasi tidak memerlukan penghapusan kolom. Rollback migrasi menghapus snapshot dan hanya boleh dipakai pada database uji kosong atau setelah riwayat yang diperlukan diamankan. Jangan menjalankannya pada invoice operasional yang masih terbuka.

`TestPlatformInvoiceRetainsOriginalCredentials` menguji pemilihan gateway lama setelah rotasi, retry dan status lookup, penyimpanan terenkripsi, respons API tanpa ciphertext, serta penolakan snapshot hilang, rusak, atau dipindahkan antar-tenant/invoice. `TestGovernanceIntegration/Lane1PlatformSubscriptionInvoiceAndWebhook200OK` menguji callback lama setelah verifier aktif diganti dan menolak signature baru pada invoice lama. Bukti ini memakai fixture; callback provider HTTPS dan rotasi merchant sandbox tetap memerlukan eksekusi terpisah.
