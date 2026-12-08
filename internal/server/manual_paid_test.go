package server

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ane/ane/internal/core"
)

func TestManualPaidIsFinalAndLateNotificationOnlyLinks(t *testing.T) {
	a := testApp(t)
	ctx := context.Background()
	m := testMerchant(t, a, "manual", 5)
	other := testMerchant(t, a, "manual_other", 5)
	h := session(t, a, m.Username, "merchant-password-123")
	otherSession := session(t, a, other.Username, "merchant-password-123")
	dev := device(t, a, m)
	o := create(t, a, m, "manual_order", "8.00")
	if _, err := a.db.Exec(ctx, "UPDATE orders SET created_at=now()-interval '5 minutes' WHERE trade_no=$1", o.TradeNo); err != nil {
		t.Fatal(err)
	}
	paidAt := time.Now().Add(-time.Second)

	if w := request(t, a, "POST", "/api/manage/mark-paid/"+o.TradeNo, map[string]any{}, otherSession); w.Code != 404 {
		t.Fatal("another merchant confirmed the order", w.Code, w.Body.String())
	}
	if w := request(t, a, "POST", "/api/manage/mark-paid/"+o.TradeNo+"?merchant_id="+strconv.FormatInt(m.ID, 10), map[string]any{}, otherSession); w.Code != 403 {
		t.Fatal("scope escalation", w.Code, w.Body.String())
	}
	w := request(t, a, "POST", "/api/manage/mark-paid/"+o.TradeNo, map[string]any{}, h)
	var result struct {
		Data Order `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 || result.Data.Status != "paid" || result.Data.ManualPaidBy == nil || *result.Data.ManualPaidBy != m.Username || result.Data.CallbackStatus != "pending" {
		t.Fatal("mark paid", w.Code, w.Body.String())
	}
	if w := request(t, a, "POST", "/api/manage/mark-paid/"+o.TradeNo, map[string]any{}, h); w.Code != 409 {
		t.Fatal("second confirmation accepted", w.Body.String())
	}
	var mails int
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM notification_events WHERE dedupe_key=$1", "paid:"+o.TradeNo).Scan(&mails); err != nil || mails != 1 {
		t.Fatal("payment notification", mails, err)
	}

	// The amount is released immediately and can be reused by a new order.
	reused := create(t, a, m, "after_manual", "8.00")
	if reused.PayAmount != o.PayAmount {
		t.Fatal("manual confirmation did not release the amount")
	}

	// Simulate the callback already delivered, then the delayed notification of the real payment arrives.
	if _, err := a.db.Exec(ctx, "UPDATE orders SET callback_status='success' WHERE trade_no=$1", o.TradeNo); err != nil {
		t.Fatal(err)
	}
	w = notice(t, a, o, dev, paidAt)
	if !strings.Contains(w.Body.String(), `"status":"matched"`) || !strings.Contains(w.Body.String(), o.TradeNo) {
		t.Fatal("late notification", w.Body.String())
	}
	got, err := scanOrder(a.db.QueryRow(ctx, "SELECT "+orderColumns+" FROM orders WHERE trade_no=$1", o.TradeNo))
	if err != nil || got.Status != "paid" || got.EventID == nil || got.CallbackStatus != "success" || got.ManualPaidBy == nil {
		t.Fatal("late notification changed the manual order", got, err)
	}
	reusedNow, err := scanOrder(a.db.QueryRow(ctx, "SELECT "+orderColumns+" FROM orders WHERE trade_no=$1", reused.TradeNo))
	if err != nil || reusedNow.Status != "pending" {
		t.Fatal("late notification paid the reused order", reusedNow.Status, err)
	}
	var unmatched int
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM notification_events WHERE merchant_id=$1 AND topic='payment_unmatched'", m.ID).Scan(&unmatched); err != nil || unmatched != 0 {
		t.Fatal("late notification raised an unmatched alert", unmatched, err)
	}

	// A duplicate payment in the same window is still reported for reconciliation.
	w = request(t, a, "POST", "/api/device/events", EventInput{NotificationID: "alipay:dup", Package: "com.eg.android.AlipayGphone", Text: "张**通过扫码向你付款" + core.Money(o.PayAmount) + "元", PostedAt: paidAt.Add(-time.Millisecond).UnixMilli()}, dev)
	if !strings.Contains(w.Body.String(), `"status":"unmatched"`) {
		t.Fatal("duplicate payment hidden", w.Body.String())
	}

	// Expired orders can be confirmed too, even after their amount was reused by a newer pending order.
	expired := create(t, a, m, "manual_expired", "9.00")
	if _, err := a.db.Exec(ctx, "UPDATE orders SET created_at=now()-interval '20 minutes',expires_at=now()-interval '10 minutes' WHERE trade_no=$1", expired.TradeNo); err != nil {
		t.Fatal(err)
	}
	successor := create(t, a, m, "after_expired", "9.00")
	if successor.PayAmount != expired.PayAmount {
		t.Fatal("expired amount not reused")
	}
	w = request(t, a, "POST", "/api/manage/mark-paid/"+expired.TradeNo, map[string]any{}, h)
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 || result.Data.Status != "paid" || result.Data.ExpiresAt.After(time.Now().Add(-9*time.Minute)) {
		t.Fatal("expired order not confirmed or window changed", w.Code, w.Body.String())
	}
	successorNow, err := scanOrder(a.db.QueryRow(ctx, "SELECT "+orderColumns+" FROM orders WHERE trade_no=$1", successor.TradeNo))
	if err != nil || successorNow.Status != "pending" {
		t.Fatal("confirming the expired order touched the reused amount", successorNow.Status, err)
	}
	// The delayed notification from inside the old window links to the expired order, not the successor.
	w = request(t, a, "POST", "/api/device/events", EventInput{NotificationID: "alipay:expired", Package: "com.eg.android.AlipayGphone", Text: "张**通过扫码向你付款" + core.Money(expired.PayAmount) + "元", PostedAt: time.Now().Add(-15 * time.Minute).UnixMilli()}, dev)
	if !strings.Contains(w.Body.String(), `"status":"matched"`) || !strings.Contains(w.Body.String(), expired.TradeNo) {
		t.Fatal("late notification for expired order", w.Body.String())
	}
	successorNow, err = scanOrder(a.db.QueryRow(ctx, "SELECT "+orderColumns+" FROM orders WHERE trade_no=$1", successor.TradeNo))
	if err != nil || successorNow.Status != "pending" {
		t.Fatal("late notification paid the successor", successorNow.Status, err)
	}
	if w := request(t, a, "POST", "/api/manage/mark-paid/"+expired.TradeNo, map[string]any{}, h); w.Code != 409 {
		t.Fatal("paid order confirmed twice", w.Body.String())
	}

	// Without any notification the manual order remains paid, and the filter exposes it by channel.
	w = request(t, a, "GET", "/api/manage/orders?payment_type=alipay&status=paid", nil, h)
	if w.Code != 200 || !strings.Contains(w.Body.String(), o.TradeNo) {
		t.Fatal("channel filter", w.Body.String())
	}
	w = request(t, a, "GET", "/api/manage/orders?payment_type=wxpay", nil, h)
	if w.Code != 200 || strings.Contains(w.Body.String(), o.TradeNo) {
		t.Fatal("wechat filter returned alipay order", w.Body.String())
	}
	if w := request(t, a, "GET", "/api/manage/orders?payment_type=bank", nil, h); w.Code != 400 {
		t.Fatal("invalid channel accepted", w.Body.String())
	}
}

func TestManualPaidBeforeLateNotificationWithoutLink(t *testing.T) {
	a := testApp(t)
	ctx := context.Background()
	m := testMerchant(t, a, "manual_nolink", 5)
	h := session(t, a, m.Username, "merchant-password-123")
	o := create(t, a, m, "manual_no_notice", "6.00")
	if w := request(t, a, "POST", "/api/manage/mark-paid/"+o.TradeNo, map[string]any{}, h); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if err := syncPoolsOnce(ctx, a, m.ID); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := a.db.QueryRow(ctx, "SELECT status FROM orders WHERE trade_no=$1", o.TradeNo).Scan(&status); err != nil || status != "paid" {
		t.Fatal("manual order lost paid status", status, err)
	}
}

func TestSchemaSevenMigratesToManualPayments(t *testing.T) {
	a := testApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, "ALTER TABLE orders DROP COLUMN manual_paid_by"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx, "UPDATE schema_version SET version=7"); err != nil {
		t.Fatal(err)
	}
	migrated, err := New(ctx, a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	var version int
	if err := a.db.QueryRow(ctx, "SELECT version FROM schema_version").Scan(&version); err != nil || version != databaseSchemaVersion {
		t.Fatal("not migrated", version, err)
	}
	m := testMerchant(t, migrated, "migrated", 3)
	if o := create(t, migrated, m, "after_migration", "1.00"); o.ManualPaidBy != nil {
		t.Fatal("new order marked manual")
	}
}

func syncPoolsOnce(ctx context.Context, a *App, id int64) error {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = syncPools(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
