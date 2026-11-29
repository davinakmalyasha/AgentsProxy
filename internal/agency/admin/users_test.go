package admin

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestUpdateUserLinkBackfillsUnownedOrders(t *testing.T) {
	pool, ctx := adminTestDB(t)
	store := NewStore(pool)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	var leadID, otherLeadID, packageID int64
	var userID, otherUserID int64
	if err := pool.QueryRow(ctx, `INSERT INTO leads (name, whatsapp)
		VALUES ('Client Link Test', $1) RETURNING id`, "+62812"+suffix).Scan(&leadID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO leads (name, whatsapp)
		VALUES ('Other Link Test', $1) RETURNING id`, "+62813"+suffix).Scan(&otherLeadID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO packages (name, slug, price)
		VALUES ('Client Link Package', $1, 1000000) RETURNING id`,
		"client-link-"+suffix).Scan(&packageID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role)
		VALUES ($1, $2, 'x', 'CLIENT') RETURNING id`,
		"client-link-"+suffix, "client-link-"+suffix+"@example.invalid").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role)
		VALUES ($1, $2, 'x', 'CLIENT') RETURNING id`,
		"client-owner-"+suffix, "client-owner-"+suffix+"@example.invalid").Scan(&otherUserID); err != nil {
		t.Fatal(err)
	}

	insertOrder := func(lead int64, owner any) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO orders
			(lead_id, package_id, total_amount, brief_data, agreed_to_terms_at, status, user_id)
			VALUES ($1, $2, 1000000, '{}', now(), 'PENDING_PAYMENT', $3)
			RETURNING id::text`, lead, packageID, owner).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	unownedOrder := insertOrder(leadID, nil)
	otherLeadOrder := insertOrder(otherLeadID, nil)
	ownedOrder := insertOrder(leadID, otherUserID)

	t.Cleanup(func() {
		bg := context.Background()
		for _, id := range []string{unownedOrder, otherLeadOrder, ownedOrder} {
			_, _ = pool.Exec(bg, `DELETE FROM orders WHERE id = $1`, id)
		}
		for _, id := range []int64{userID, otherUserID} {
			_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, id)
		}
		for _, id := range []int64{leadID, otherLeadID} {
			_, _ = pool.Exec(bg, `DELETE FROM leads WHERE id = $1`, id)
		}
		_, _ = pool.Exec(bg, `DELETE FROM packages WHERE id = $1`, packageID)
	})

	updated, err := store.UpdateUser(ctx, userID, nil, nil, nil, &leadID, false)
	if err != nil {
		t.Fatal(err)
	}
	if updated.LeadID == nil || *updated.LeadID != leadID {
		t.Fatalf("linked lead = %v, want %d", updated.LeadID, leadID)
	}

	var gotUser, gotOtherLeadUser, gotOwnedUser pgtype.Int8
	if err := pool.QueryRow(ctx, `SELECT user_id FROM orders WHERE id = $1`, unownedOrder).Scan(&gotUser); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT user_id FROM orders WHERE id = $1`, otherLeadOrder).Scan(&gotOtherLeadUser); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT user_id FROM orders WHERE id = $1`, ownedOrder).Scan(&gotOwnedUser); err != nil {
		t.Fatal(err)
	}
	if !gotUser.Valid || gotUser.Int64 != userID {
		t.Fatalf("unowned lead order user_id = %+v, want %d", gotUser, userID)
	}
	if gotOtherLeadUser.Valid {
		t.Fatalf("other lead order user_id = %+v, want NULL", gotOtherLeadUser)
	}
	if !gotOwnedUser.Valid || gotOwnedUser.Int64 != otherUserID {
		t.Fatalf("already-owned order user_id = %+v, want %d", gotOwnedUser, otherUserID)
	}
}
