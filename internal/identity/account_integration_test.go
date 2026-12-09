//go:build integration

package identity_test

import (
	"context"
	"strings"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

func TestMeCarriesSettingsAndPhone(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada Obi")

	me := a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "")
	user := me.Data["user"].(map[string]any)
	if user["phoneNumber"] != "+234 801 234 5678" {
		t.Fatalf("the owner should see their phone: %v", user["phoneNumber"])
	}
	prefs := user["preferences"].(map[string]any)
	if prefs["theme"] != "system" || prefs["shareActivity"] != true || prefs["push"].(map[string]any)["social"] != true {
		t.Fatalf("unexpected defaults: %v", prefs)
	}
	if me.Queries != 1 {
		t.Fatalf("GET /me used %d queries", me.Queries)
	}

	// Changing the phone keeps it sealed; clearing it removes it.
	a.Call("PATCH", "/me", ada.Access, map[string]any{"phoneNumber": "+44 20 7946 0000"}).Expect(t, 200, "")
	var sealed *string
	a.Pool.QueryRow(context.Background(), "SELECT phone_encrypted FROM users WHERE id = $1", ada.UserID).Scan(&sealed)
	if sealed == nil || strings.Contains(*sealed, "7946") {
		t.Fatalf("phone not sealed: %v", sealed)
	}
	cleared := a.Call("PATCH", "/me", ada.Access, map[string]any{"phoneNumber": ""}).Expect(t, 200, "")
	if cleared.Data["user"].(map[string]any)["phoneNumber"] != "" {
		t.Fatal("phone should be cleared")
	}
	a.Call("PATCH", "/me", ada.Access, map[string]any{"phoneNumber": "call me"}).Expect(t, 400, "VALIDATION_FAILED")
}

func TestPreferences(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")

	updated := a.Call("PATCH", "/me/preferences", ada.Access, map[string]any{
		"theme": "dark", "shareActivity": false,
		"preferredCategories": []string{"afrobeats", "tech", "afrobeats"},
		"push":                map[string]any{"eventChat": false},
	}).Expect(t, 200, "")
	prefs := updated.Data["user"].(map[string]any)["preferences"].(map[string]any)
	push := prefs["push"].(map[string]any)
	if prefs["theme"] != "dark" || prefs["shareActivity"] != false || push["eventChat"] != false || push["reminders"] != true {
		t.Fatalf("unexpected preferences: %v", prefs)
	}
	if got := prefs["preferredCategories"].([]any); len(got) != 2 {
		t.Fatalf("duplicates should be dropped: %v", got)
	}
	if updated.Queries != 1 {
		t.Fatalf("PATCH /me/preferences used %d queries", updated.Queries)
	}

	// Leaving a field out leaves it alone; an empty list clears.
	again := a.Call("PATCH", "/me/preferences", ada.Access, map[string]any{"weeklyDigest": false}).Expect(t, 200, "")
	prefs = again.Data["user"].(map[string]any)["preferences"].(map[string]any)
	if prefs["theme"] != "dark" || len(prefs["preferredCategories"].([]any)) != 2 {
		t.Fatalf("untouched fields changed: %v", prefs)
	}
	cleared := a.Call("PATCH", "/me/preferences", ada.Access, map[string]any{"preferredCategories": []string{}}).Expect(t, 200, "")
	if len(cleared.Data["user"].(map[string]any)["preferences"].(map[string]any)["preferredCategories"].([]any)) != 0 {
		t.Fatal("an empty list should clear the categories")
	}

	a.Call("PATCH", "/me/preferences", ada.Access, map[string]any{"theme": "neon"}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("PATCH", "/me/preferences", ada.Access, map[string]any{"preferredCategories": []string{"Not A Slug!"}}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("PATCH", "/me/preferences", ada.Access, map[string]any{"push": map[string]any{"everything": false}}).Expect(t, 400, "UNKNOWN_FIELD")
}

func TestOnboardingNeedsAHandleAndWelcomesOnce(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada Obi")

	a.Call("POST", "/me/onboarding/complete", ada.Access, nil).Expect(t, 400, "HANDLE_REQUIRED")
	a.SetHandle(ada)

	done := a.Call("POST", "/me/onboarding/complete", ada.Access, nil).Expect(t, 200, "")
	if done.Data["user"].(map[string]any)["onboardingCompleted"] != true {
		t.Fatal("onboarding should be complete")
	}
	if welcome := a.Outbox.Last(t, ada.Email); welcome.Subject != "Welcome to Vera" || !strings.Contains(welcome.Text, "Ada.") {
		t.Fatalf("expected the welcome email, got %q", welcome.Subject)
	}

	// Finishing again is fine and sends nothing new.
	a.Outbox.Forget(ada.Email)
	a.Call("POST", "/me/onboarding/complete", ada.Access, nil).Expect(t, 200, "")
	if a.Outbox.Has(ada.Email) {
		t.Fatal("the welcome email went twice")
	}
}

func TestChangingTheSignInEmail(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bola := a.SignUp("Bola")
	next := testapp.NewEmail()
	// Ada is also signed in on another phone.
	a.Call("POST", "/auth/code", "", map[string]any{"email": ada.Email}).Expect(t, 200, "")
	otherPhone := a.Call("POST", "/auth/code/verify", "", map[string]any{"email": ada.Email, "code": a.Outbox.Code(t, ada.Email)}).Expect(t, 200, "")
	otherAccess, _, _ := testapp.Session(otherPhone.Data)
	a.Pool.Exec(context.Background(), "DELETE FROM email_codes WHERE email = $1", ada.Email)

	a.Call("POST", "/me/email/change", ada.Access, map[string]any{"email": ada.Email}).Expect(t, 400, "EMAIL_UNCHANGED")

	// A code goes to the new address, and another to the one in use now.
	a.Call("POST", "/me/email/change", ada.Access, map[string]any{"email": next}).Expect(t, 200, "")
	code, current := a.Outbox.Code(t, next), a.Outbox.Code(t, ada.Email)
	me := a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "")
	if me.Data["user"].(map[string]any)["pendingEmail"] != next {
		t.Fatal("the new address should be pending")
	}

	// Bola can't use the codes sent for Ada's change, even naming the same
	// address: she was sent no code for her own current email.
	a.Call("POST", "/me/email/confirm", bola.Access, map[string]any{"email": next, "code": code, "currentCode": current}).Expect(t, 400, "OTP_EXPIRED")
	// Someone holding only Ada's session, without her current inbox, can't move the account.
	wrong := "000000"
	if current == wrong {
		wrong = "111111"
	}
	refused := a.Call("POST", "/me/email/confirm", ada.Access, map[string]any{"email": next, "code": code, "currentCode": wrong}).Expect(t, 400, "OTP_INVALID")
	if refused.Data != nil && refused.Data["field"] != nil && refused.Data["field"] != "currentCode" {
		t.Fatalf("refusal: %v", refused.Data)
	}
	a.Call("POST", "/me/email/confirm", ada.Access, map[string]any{"email": next, "code": code}).Expect(t, 400, "VALIDATION_FAILED")

	confirmed := a.Call("POST", "/me/email/confirm", ada.Access, map[string]any{"email": next, "code": code, "currentCode": current}).Expect(t, 200, "")
	user := confirmed.Data["user"].(map[string]any)
	if user["email"] != next || user["pendingEmail"] != nil {
		t.Fatalf("email not switched: %v", user)
	}
	if notice := a.Outbox.Last(t, ada.Email); notice.Subject != "Your Vera email was changed" {
		t.Fatalf("the old address should be told, got %q", notice.Subject)
	}
	// Every other device is signed out; this one stays.
	a.Call("GET", "/me", otherAccess, nil).Expect(t, 401, "UNAUTHORIZED")
	a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "")

	// The new address signs in to the same account; the old one no longer does.
	a.Call("POST", "/auth/code", "", map[string]any{"email": next}).Expect(t, 200, "")
	signedIn := a.Call("POST", "/auth/code/verify", "", map[string]any{"email": next, "code": a.Outbox.Code(t, next)}).Expect(t, 200, "")
	if signedIn.Data["user"].(map[string]any)["id"] != ada.UserID {
		t.Fatal("the new email should sign in to Ada's account")
	}

	// An address another account uses is only refused after its inbox is proven.
	a.Pool.Exec(context.Background(), "DELETE FROM email_codes WHERE email = ANY($1)", []string{bola.Email, next})
	a.Call("POST", "/me/email/change", ada.Access, map[string]any{"email": bola.Email}).Expect(t, 200, "")
	a.Call("POST", "/me/email/confirm", ada.Access, map[string]any{
		"email": bola.Email, "code": a.Outbox.Code(t, bola.Email), "currentCode": a.Outbox.Code(t, next),
	}).Expect(t, 409, "EMAIL_TAKEN")

	// Cancelling makes outstanding codes useless.
	other := testapp.NewEmail()
	a.Pool.Exec(context.Background(), "DELETE FROM email_codes WHERE email = $1", next)
	a.Call("POST", "/me/email/change", ada.Access, map[string]any{"email": other}).Expect(t, 200, "")
	a.Call("DELETE", "/me/email/change", ada.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/me/email/confirm", ada.Access, map[string]any{
		"email": other, "code": a.Outbox.Code(t, other), "currentCode": a.Outbox.Code(t, next),
	}).Expect(t, 400, "OTP_EXPIRED")
}

func TestDeletingAnAccount(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bola := a.SignUp("Bola")
	adaHandle := a.SetHandle(ada)
	a.Call("POST", "/people/"+bola.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/people/"+ada.UserID+"/follow", bola.Access, nil).Expect(t, 200, "")
	a.Call("PUT", "/sessions/current/push-token", ada.Access, map[string]any{"token": "ExponentPushToken[abcdefghij1234567890]"}).Expect(t, 200, "")

	check := a.Call("GET", "/me/deletion", ada.Access, nil).Expect(t, 200, "")
	if check.Data["canDelete"] != true || check.Data["eraseWithinDays"] != float64(30) {
		t.Fatalf("unexpected check: %v", check.Data)
	}

	a.Call("POST", "/me/deletion/code", ada.Access, nil).Expect(t, 200, "")
	code := a.Outbox.Code(t, ada.Email)
	// Another account can't spend Ada's code.
	a.Call("POST", "/me/deletion", bola.Access, map[string]any{"code": code}).Expect(t, 400, "OTP_EXPIRED")
	a.Call("POST", "/me/deletion", ada.Access, map[string]any{"code": code}).Expect(t, 200, "")

	if notice := a.Outbox.Last(t, ada.Email); notice.Subject != "Your Vera account is deleted" {
		t.Fatalf("expected the deletion email, got %q", notice.Subject)
	}
	// Signed out at once.
	a.Call("GET", "/me", ada.Access, nil).Expect(t, 401, "UNAUTHORIZED")
	a.Call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).Expect(t, 401, "UNAUTHORIZED")
	// Gone for everyone else, and their counts are right.
	a.Call("GET", "/people/@"+adaHandle, bola.Access, nil).Expect(t, 404, "USER_NOT_FOUND")
	bolaMe := a.Call("GET", "/me", bola.Access, nil).Expect(t, 200, "").Data["user"].(map[string]any)
	if bolaMe["followersCount"] != float64(0) || bolaMe["followingCount"] != float64(0) {
		t.Fatalf("Bola's counts weren't updated: %v", bolaMe)
	}

	// Nothing personal is left on the row, and no push token on any session.
	var fullName, email string
	var phone, handle *string
	a.Pool.QueryRow(context.Background(), "SELECT full_name, email, phone_encrypted, handle FROM users WHERE id = $1", ada.UserID).Scan(&fullName, &email, &phone, &handle)
	if fullName != "Deleted user" || !strings.HasSuffix(email, "@deleted.vera.invalid") || phone != nil || handle != nil {
		t.Fatalf("profile not wiped: %s %s %v %v", fullName, email, phone, handle)
	}
	var tokens int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM sessions WHERE user_id = $1 AND push_token_hash IS NOT NULL", ada.UserID).Scan(&tokens)
	if tokens != 0 {
		t.Fatal("push tokens survived the deletion")
	}

	// The address is free: it can make a new account.
	a.Pool.Exec(context.Background(), "DELETE FROM email_codes WHERE email = $1", ada.Email)
	a.Call("POST", "/auth/code", "", map[string]any{"email": ada.Email}).Expect(t, 200, "")
	again := a.Call("POST", "/auth/code/verify", "", map[string]any{"email": ada.Email, "code": a.Outbox.Code(t, ada.Email)}).Expect(t, 200, "")
	if again.Data["status"] != "needs_profile" {
		t.Fatalf("the freed address should start a new account: %v", again.Data)
	}
}

func TestPushTokensFollowTheSession(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	token := "ExponentPushToken[zyxwvutsrq0987654321]"

	a.Call("PUT", "/sessions/current/push-token", ada.Access, map[string]any{"token": "not-a-token"}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("PUT", "/sessions/current/push-token", ada.Access, map[string]any{"token": token}).Expect(t, 200, "")

	var sealed string
	a.Pool.QueryRow(context.Background(), "SELECT push_token_encrypted FROM sessions WHERE id = $1", ada.SessionID).Scan(&sealed)
	if strings.Contains(sealed, "zyxwv") {
		t.Fatal("the push token is stored in the clear")
	}

	// The same phone signs in as someone else: the token moves with it.
	bola := a.SignUp("Bola")
	a.Call("PUT", "/sessions/current/push-token", bola.Access, map[string]any{"token": token}).Expect(t, 200, "")
	var holders []string
	rows, _ := a.Pool.Query(context.Background(), "SELECT id::text FROM sessions WHERE push_token_hash IS NOT NULL AND id = ANY($1)", []string{ada.SessionID, bola.SessionID})
	for rows.Next() {
		var id string
		rows.Scan(&id)
		holders = append(holders, id)
	}
	if len(holders) != 1 || holders[0] != bola.SessionID {
		t.Fatalf("token should be on Bola's session only: %v", holders)
	}

	// Signing out drops it.
	a.Call("POST", "/auth/signout", "", map[string]any{"refreshToken": bola.Refresh}).Expect(t, 200, "")
	var left int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM sessions WHERE id = $1 AND push_token_hash IS NOT NULL", bola.SessionID).Scan(&left)
	if left != 0 {
		t.Fatal("a signed-out session kept its push token")
	}
}
