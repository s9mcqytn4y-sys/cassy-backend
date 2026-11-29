package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
)

var ErrInvalidSettings = errors.New("invalid store settings")

// StoreSettingsPatch is a partial update; nil fields keep their current value.
type StoreSettingsPatch struct {
	VoidRefundOwnerThreshold *int64    `json:"void_refund_owner_threshold"`
	CashierMaxDiscountBPS    *int64    `json:"cashier_max_discount_bps"`
	CashVarianceTolerance    *int64    `json:"cash_variance_tolerance"`
	CashierHandlesBar        *bool     `json:"cashier_handles_bar"`
	TableIdleCloseMinutes    *int      `json:"table_idle_close_minutes"`
	QROrderingPaused         *bool     `json:"qr_ordering_paused"`
	StaticQRISFallbackMode   *string   `json:"static_qris_fallback_mode"`
	RefundWindowCashierDays  *int      `json:"refund_window_cashier_days"`
	RefundWindowOwnerDays    *int      `json:"refund_window_owner_days"`
	CashRoundingStep         *int      `json:"cash_rounding_step"`
	OutletDailyExpenseLimit  *int64    `json:"outlet_daily_expense_limit"`
	DefaultOpeningFloat      *int64    `json:"default_opening_float"`
	CashierSeesExpectedCash  *bool     `json:"cashier_sees_expected_cash"`
	GatewayPartialRefunds    *bool     `json:"gateway_partial_refunds"`
	TableTimeLimitMinutes    *int      `json:"table_time_limit_minutes"`
	TableTimerWarningMinutes *int      `json:"table_timer_warning_minutes"`
	QRServiceMode            *string   `json:"qr_service_mode"`
	OfflineMaxHours          *int      `json:"offline_max_hours"`
	OfflineMaxOrders         *int      `json:"offline_max_orders"`
	StockApprovalLimit       *int64    `json:"stock_approval_limit"`
	EnabledPaymentMethods    *[]string `json:"enabled_payment_methods"`
}

// SettingsService lets owners change operating policies without a developer (owner decision K3).
type SettingsService struct {
	db                     *sqlx.DB
	settingsRepo           *postgres.SettingsRepository
	requireVerifiedGateway bool
	onSettingsChanged      func(storeID uuid.UUID)
}

func NewSettingsService(db *sqlx.DB) *SettingsService {
	return &SettingsService{db: db, settingsRepo: postgres.NewSettingsRepository()}
}

// SetRequireVerifiedGateway enforces validation_status == "valid" before enabling digital methods.
func (s *SettingsService) SetRequireVerifiedGateway(required bool) {
	s.requireVerifiedGateway = required
}

// SetOnSettingsChanged registers a cache-invalidation hook invoked after store settings commit.
func (s *SettingsService) SetOnSettingsChanged(fn func(storeID uuid.UUID)) {
	s.onSettingsChanged = fn
}

// Get is readable by any signed-in staff member of the store: POS screens need the thresholds.
func (s *SettingsService) Get(ctx context.Context, actor *AuthenticatedStaff) (domain.StoreSettings, error) {
	if actor == nil {
		return domain.StoreSettings{}, ErrInvalidSession
	}
	var out domain.StoreSettings
	err := database.WithTenantTx(ctx, s.db, actor.Staff.Store.ID, func(tx *sqlx.Tx) error {
		var err error
		out, err = s.settingsRepo.GetStoreSettings(ctx, tx, actor.Staff.Store.ID)
		return err
	})
	return out, err
}

func touchesOwnerOnlySettings(patch StoreSettingsPatch) bool {
	return patch.VoidRefundOwnerThreshold != nil ||
		patch.CashierMaxDiscountBPS != nil ||
		patch.CashVarianceTolerance != nil ||
		patch.CashierHandlesBar != nil ||
		patch.StaticQRISFallbackMode != nil ||
		patch.RefundWindowCashierDays != nil ||
		patch.RefundWindowOwnerDays != nil ||
		patch.CashRoundingStep != nil ||
		patch.OutletDailyExpenseLimit != nil ||
		patch.DefaultOpeningFloat != nil ||
		patch.CashierSeesExpectedCash != nil ||
		patch.GatewayPartialRefunds != nil ||
		patch.OfflineMaxHours != nil ||
		patch.OfflineMaxOrders != nil ||
		patch.StockApprovalLimit != nil ||
		patch.EnabledPaymentMethods != nil
}

// Update merges the patch, validates it, saves it, and audits old -> new values.
func (s *SettingsService) Update(ctx context.Context, actor *AuthenticatedStaff, patch StoreSettingsPatch) (domain.StoreSettings, error) {
	if actor == nil {
		return domain.StoreSettings{}, ErrInvalidSession
	}
	if touchesOwnerOnlySettings(patch) {
		if !actor.Can(rbac.StoreSettingsManage) {
			return domain.StoreSettings{}, ErrForbidden
		}
	} else if !actor.Can(rbac.StoreOpsManage) && !actor.Can(rbac.StoreSettingsManage) {
		return domain.StoreSettings{}, ErrForbidden
	}
	storeID := actor.Staff.Store.ID
	var out domain.StoreSettings
	err := database.WithTenantTx(ctx, s.db, storeID, func(tx *sqlx.Tx) error {
		before, err := s.settingsRepo.GetStoreSettings(ctx, tx, storeID)
		if err != nil {
			return err
		}
		after := before
		if patch.VoidRefundOwnerThreshold != nil {
			after.VoidRefundOwnerThreshold = *patch.VoidRefundOwnerThreshold
		}
		if patch.CashierMaxDiscountBPS != nil {
			after.CashierMaxDiscountBPS = *patch.CashierMaxDiscountBPS
		}
		if patch.CashVarianceTolerance != nil {
			after.CashVarianceTolerance = *patch.CashVarianceTolerance
		}
		if patch.CashierHandlesBar != nil {
			after.CashierHandlesBar = *patch.CashierHandlesBar
		}
		if patch.TableIdleCloseMinutes != nil {
			after.TableIdleCloseMinutes = *patch.TableIdleCloseMinutes
		}
		if patch.QROrderingPaused != nil {
			after.QROrderingPaused = *patch.QROrderingPaused
		}
		if patch.StaticQRISFallbackMode != nil {
			after.StaticQRISFallbackMode = *patch.StaticQRISFallbackMode
		}
		if patch.RefundWindowCashierDays != nil {
			after.RefundWindowCashierDays = *patch.RefundWindowCashierDays
		}
		if patch.RefundWindowOwnerDays != nil {
			after.RefundWindowOwnerDays = *patch.RefundWindowOwnerDays
		}
		if patch.CashRoundingStep != nil {
			after.CashRoundingStep = *patch.CashRoundingStep
		}
		if patch.OutletDailyExpenseLimit != nil {
			after.OutletDailyExpenseLimit = *patch.OutletDailyExpenseLimit
		}
		if patch.DefaultOpeningFloat != nil {
			after.DefaultOpeningFloat = *patch.DefaultOpeningFloat
		}
		if patch.CashierSeesExpectedCash != nil {
			after.CashierSeesExpectedCash = *patch.CashierSeesExpectedCash
		}
		if patch.GatewayPartialRefunds != nil {
			after.GatewayPartialRefunds = *patch.GatewayPartialRefunds
		}
		if patch.TableTimeLimitMinutes != nil {
			after.TableTimeLimitMinutes = *patch.TableTimeLimitMinutes
		}
		if patch.TableTimerWarningMinutes != nil {
			after.TableTimerWarningMinutes = *patch.TableTimerWarningMinutes
		}
		if patch.QRServiceMode != nil {
			after.QRServiceMode = *patch.QRServiceMode
		}
		if patch.OfflineMaxHours != nil {
			after.OfflineMaxHours = *patch.OfflineMaxHours
		}
		if patch.OfflineMaxOrders != nil {
			after.OfflineMaxOrders = *patch.OfflineMaxOrders
		}
		if patch.StockApprovalLimit != nil {
			after.StockApprovalLimit = *patch.StockApprovalLimit
		}
		var updatedMethods []string
		if patch.EnabledPaymentMethods != nil {
			var normErr error
			updatedMethods, normErr = normalizeEnabledPaymentMethods(*patch.EnabledPaymentMethods)
			if normErr != nil {
				return normErr
			}
			enablingGateway := false
			beforeSet := map[string]bool{}
			for _, m := range before.EnabledPaymentMethods {
				beforeSet[m] = true
			}
			for _, m := range updatedMethods {
				if isMidtransGatewayMethod(domain.PaymentMethod(m)) && !beforeSet[m] {
					enablingGateway = true
					break
				}
			}
			if enablingGateway {
				exists, valid, cErr := s.settingsRepo.MidtransCredentialStatus(ctx, tx, storeID)
				if cErr != nil {
					return cErr
				}
				if (exists && !valid) || (!exists && s.requireVerifiedGateway) {
					return errors.Join(ErrInvalidSettings, errors.New("kredensial Midtrans gerai harus terverifikasi (valid) sebelum mengaktifkan pembayaran digital"))
				}
			}
			after.EnabledPaymentMethods = updatedMethods
		}
		if err := validateStoreSettings(after); err != nil {
			return err
		}
		if err := s.settingsRepo.UpsertStoreSettings(ctx, tx, after, actor.Staff.UserID); err != nil {
			return err
		}
		if patch.EnabledPaymentMethods != nil {
			if err := s.settingsRepo.UpdateStorePaymentMethods(ctx, tx, storeID, updatedMethods); err != nil {
				return err
			}
		}
		meta, _ := json.Marshal(map[string]any{"before": before, "after": after})
		actorID := actor.Staff.UserID
		if err := postgres.InsertAuditLog(ctx, tx, &domain.AuditLog{
			StoreID: storeID, ActorID: &actorID, ActorName: actor.Staff.FullName, Action: "STORE_SETTINGS_CHANGED",
			Reason: "Pengaturan operasional toko diubah owner", ReferenceID: storeID.String(), Metadata: string(meta),
		}); err != nil {
			return err
		}
		out = after
		return nil
	})
	if err == nil && s.onSettingsChanged != nil {
		s.onSettingsChanged(storeID)
	}
	return out, err
}

func normalizeEnabledPaymentMethods(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.Join(ErrInvalidSettings, errors.New("minimal satu metode pembayaran harus aktif"))
	}
	allowed := map[string]bool{
		string(domain.PaymentMethodQRIS):         true,
		string(domain.PaymentMethodBankTransfer): true,
		string(domain.PaymentMethodGoPay):        true,
		string(domain.PaymentMethodShopeePay):    true,
		string(domain.PaymentMethodCash):         true,
		string(domain.PaymentMethodStaticQRIS):   true,
		string(domain.PaymentMethodEDC):          true,
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		m := strings.ToLower(strings.TrimSpace(item))
		if !allowed[m] {
			return nil, errors.Join(ErrInvalidSettings, errors.New("metode pembayaran tidak dikenal: "+m))
		}
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out, nil
}

func validateStoreSettings(s domain.StoreSettings) error {
	switch {
	case s.VoidRefundOwnerThreshold < 0, s.CashVarianceTolerance < 0:
		return errors.Join(ErrInvalidSettings, errors.New("nominal tidak boleh negatif"))
	case s.CashierMaxDiscountBPS < 0 || s.CashierMaxDiscountBPS > 10000:
		return errors.Join(ErrInvalidSettings, errors.New("batas diskon kasir harus 0-10000 bps (0-100%)"))
	case s.TableIdleCloseMinutes < 5 || s.TableIdleCloseMinutes > 240:
		return errors.Join(ErrInvalidSettings, errors.New("waktu tutup meja otomatis harus 5-240 menit"))
	case s.RefundWindowCashierDays < 0 || s.RefundWindowCashierDays > 30 || s.RefundWindowOwnerDays < 0 || s.RefundWindowOwnerDays > 30:
		return errors.Join(ErrInvalidSettings, errors.New("batas waktu refund harus 0-30 hari"))
	case s.OutletDailyExpenseLimit < 0 || s.OutletDailyExpenseLimit > 100_000_000 || s.DefaultOpeningFloat < 0 || s.DefaultOpeningFloat > 100_000_000:
		return errors.Join(ErrInvalidSettings, errors.New("batas pengeluaran kas outlet dan modal awal default harus 0 - Rp100.000.000"))
	case s.CashRoundingStep != 0 && s.CashRoundingStep != 100 && s.CashRoundingStep != 500:
		return errors.Join(ErrInvalidSettings, errors.New("pembulatan tunai harus 0 (nonaktif), 100, atau 500"))
	case s.TableTimeLimitMinutes != 0 && (s.TableTimeLimitMinutes < 15 || s.TableTimeLimitMinutes > 480):
		return errors.Join(ErrInvalidSettings, errors.New("batas waktu meja harus 0 (nonaktif) atau 15-480 menit"))
	case s.TableTimerWarningMinutes < 1 || s.TableTimerWarningMinutes > 60:
		return errors.Join(ErrInvalidSettings, errors.New("peringatan timer meja harus 1-60 menit"))
	case s.TableTimeLimitMinutes != 0 && s.TableTimerWarningMinutes >= s.TableTimeLimitMinutes:
		return errors.Join(ErrInvalidSettings, errors.New("peringatan timer meja harus lebih pendek dari batas waktu meja"))
	case s.RefundWindowOwnerDays < s.RefundWindowCashierDays:
		return errors.Join(ErrInvalidSettings, errors.New("batas waktu refund owner tidak boleh lebih pendek dari kasir"))
	case s.StaticQRISFallbackMode != domain.StaticQRISFallbackOff && s.StaticQRISFallbackMode != domain.StaticQRISFallbackAuto && s.StaticQRISFallbackMode != domain.StaticQRISFallbackForced:
		return errors.Join(ErrInvalidSettings, errors.New("mode QRIS statis harus off, auto, atau forced"))
	case s.QRServiceMode != domain.QRServicePickup && s.QRServiceMode != domain.QRServiceTable:
		return errors.Join(ErrInvalidSettings, errors.New("mode layanan QR harus pickup atau table"))
	case s.OfflineMaxHours < 1 || s.OfflineMaxHours > 72:
		return errors.Join(ErrInvalidSettings, errors.New("batas waktu offline harus 1-72 jam"))
	case s.OfflineMaxOrders < 10 || s.OfflineMaxOrders > 5000:
		return errors.Join(ErrInvalidSettings, errors.New("batas pesanan offline harus 10-5000 pesanan"))
	case s.StockApprovalLimit < 0 || s.StockApprovalLimit > 100_000_000:
		return errors.Join(ErrInvalidSettings, errors.New("batas persetujuan stok harus 0 - Rp100.000.000"))
	}
	return nil
}
