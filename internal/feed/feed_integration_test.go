//go:build integration

package feed_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

type event struct{ id, dateID, tierID string }

func hostEvent(t *testing.T, a *testapp.App, host testapp.SignedIn, publish bool) event {
	t.Helper()
	start := time.Now().Add(10 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Feed Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(4 * time.Hour).UTC().Format(time.RFC3339),
		"tiers": []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 50}}, "publish": publish,
	}).Expect(t, 201, "")
	return event{
		id:     created.Data["event"].(map[string]any)["id"].(string),
		dateID: created.Data["date"].(map[string]any)["id"].(string),
		tierID: created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string),
	}
}

func attend(t *testing.T, a *testapp.App, e event, who testapp.SignedIn) {
	t.Helper()
	a.Call("POST", "/events/"+e.id+"/checkout", who.Access, map[string]any{"dateId": e.dateID, "tierId": e.tierID, "quantity": 1}).Expect(t, 201, "")
}

// upload asks for a permission and "sends" a file under it.
func upload(t *testing.T, a *testapp.App, who testapp.SignedIn, kind, format string, bytes int64) string {
	t.Helper()
	permission := a.Call("POST", "/uploads", who.Access, map[string]any{"purpose": "post_media", "kind": kind}).Expect(t, 201, "").Data
	a.Cloudinary.Upload(permission, kind, format, bytes)
	return permission["uploadId"].(string)
}

func post(t *testing.T, a *testapp.App, who testapp.SignedIn, e event, body map[string]any) testapp.Response {
	t.Helper()
	return a.Call("POST", "/events/"+e.id+"/feed", who.Access, body)
}

func TestUploadPermissionsAreSignedForOneServerNamedFile(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	permission := a.Call("POST", "/uploads", ada.Access, map[string]any{"purpose": "post_media", "kind": "video"}).Expect(t, 201, "").Data
	fields := permission["fields"].(map[string]any)
	if !strings.HasPrefix(fields["public_id"].(string), "vera/posts/"+ada.UserID+"/") || fields["overwrite"] != "false" ||
		fields["allowed_formats"] != "mp4,mov,webm" || fields["signature"] == "" || fields["api_key"] != "test-key" {
		t.Fatalf("fields: %v", fields)
	}
	if !strings.HasSuffix(permission["url"].(string), "/v1_1/vera-test/video/upload") || permission["maxBytes"] != float64(100<<20) {
		t.Fatalf("permission: %v", permission)
	}
	for _, secret := range []string{"secret", "fake-cloudinary-secret"} {
		for _, value := range fields {
			if value == secret {
				t.Fatal("the API secret was handed out")
			}
		}
	}
	a.Call("POST", "/uploads", ada.Access, map[string]any{"purpose": "avatar_maybe", "kind": "image"}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("POST", "/uploads", ada.Access, map[string]any{"purpose": "post_media", "kind": "pdf"}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("POST", "/uploads", "", map[string]any{"purpose": "post_media", "kind": "image"}).Expect(t, 401, "UNAUTHORIZED")
}

func TestPostingWithPhotosAndVideos(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	other := a.SignUp("Other")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	attend(t, a, e, other)

	photo := upload(t, a, fan, "image", "jpg", 2<<20)
	clip := upload(t, a, fan, "video", "mp4", 40<<20)
	created := post(t, a, fan, e, map[string]any{"caption": "  Front row!  ", "uploadIds": []string{clip, photo}, "clientId": "p-1"}).Expect(t, 201, "")
	if created.Queries > 8 {
		t.Fatalf("posting took %d queries", created.Queries)
	}
	p := created.Data["post"].(map[string]any)
	media := p["media"].([]any)
	if p["caption"] != "Front row!" || len(media) != 2 || media[0].(map[string]any)["kind"] != "video" ||
		media[0].(map[string]any)["durationMs"] != float64(12500) || !strings.HasPrefix(media[1].(map[string]any)["url"].(string), "https://") {
		t.Fatalf("post: %v", p)
	}
	// A retry returns the same post without touching the files again.
	again := post(t, a, fan, e, map[string]any{"caption": "Front row!", "uploadIds": []string{clip, photo}, "clientId": "p-1"}).Expect(t, 200, "")
	if again.Data["post"].(map[string]any)["id"] != p["id"] {
		t.Fatal("a retry made a second post")
	}
	// A file goes in one post only.
	post(t, a, fan, e, map[string]any{"uploadIds": []string{photo}}).Expect(t, 400, "UPLOAD_NOT_FOUND")

	// Files are checked before they're used.
	notSent := a.Call("POST", "/uploads", fan.Access, map[string]any{"purpose": "post_media", "kind": "image"}).Expect(t, 201, "").Data["uploadId"].(string)
	post(t, a, fan, e, map[string]any{"uploadIds": []string{notSent}}).Expect(t, 400, "UPLOAD_NOT_FINISHED")
	post(t, a, fan, e, map[string]any{"uploadIds": []string{upload(t, a, fan, "image", "jpg", 16<<20)}}).Expect(t, 400, "UPLOAD_TOO_LARGE")
	post(t, a, fan, e, map[string]any{"uploadIds": []string{upload(t, a, fan, "image", "gif", 1<<20)}}).Expect(t, 400, "UPLOAD_REJECTED")
	post(t, a, fan, e, map[string]any{"uploadIds": []string{upload(t, a, other, "image", "jpg", 1<<20)}}).Expect(t, 400, "UPLOAD_NOT_FOUND")
	post(t, a, fan, e, map[string]any{"caption": "   "}).Expect(t, 400, "VALIDATION_FAILED")
	post(t, a, fan, e, map[string]any{"caption": strings.Repeat("a", 801)}).Expect(t, 400, "VALIDATION_FAILED")
	many := []string{}
	for range 7 {
		many = append(many, upload(t, a, fan, "image", "png", 1<<20))
	}
	post(t, a, fan, e, map[string]any{"uploadIds": many}).Expect(t, 400, "VALIDATION_FAILED")
	post(t, a, fan, e, map[string]any{"uploadIds": []string{many[0], many[0]}}).Expect(t, 400, "VALIDATION_FAILED")

	feed := a.Call("GET", "/events/"+e.id+"/feed", other.Access, nil).Expect(t, 200, "")
	if feed.Queries > 3 || len(feed.Data["posts"].([]any)) != 1 || feed.Data["canPost"] != true {
		t.Fatalf("feed (%d queries): %v", feed.Queries, feed.Data)
	}
}

func TestReadingIsOpenButTakingPartNeedsATicket(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	outsider := a.SignUp("Outsider")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	id := post(t, a, fan, e, map[string]any{"caption": "hello"}).Expect(t, 201, "").Data["post"].(map[string]any)["id"].(string)

	feed := a.Call("GET", "/events/"+e.id+"/feed", outsider.Access, nil).Expect(t, 200, "")
	if feed.Data["canPost"] != false || len(feed.Data["posts"].([]any)) != 1 {
		t.Fatalf("an outsider's view: %v", feed.Data)
	}
	post(t, a, outsider, e, map[string]any{"caption": "me too"}).Expect(t, 403, "TICKET_REQUIRED")
	a.Call("PUT", "/posts/"+id+"/like", outsider.Access, nil).Expect(t, 404, "POST_NOT_FOUND")
	a.Call("POST", "/posts/"+id+"/comments", outsider.Access, map[string]any{"body": "hi"}).Expect(t, 404, "POST_NOT_FOUND")
	a.Call("GET", "/events/"+e.id+"/feed", "", nil).Expect(t, 401, "UNAUTHORIZED")

	draft := hostEvent(t, a, host, false)
	a.Call("GET", "/events/"+draft.id+"/feed", fan.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")
	post(t, a, host, draft, map[string]any{"caption": "draft note"}).Expect(t, 201, "")
}

func TestLikesCommentsAndWhoMayRemoveThem(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	friend := a.SignUp("Friend Person")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	attend(t, a, e, friend)
	id := post(t, a, fan, e, map[string]any{"caption": "Look"}).Expect(t, 201, "").Data["post"].(map[string]any)["id"].(string)

	for range 2 { // liking twice counts once
		if liked := a.Call("PUT", "/posts/"+id+"/like", friend.Access, nil).Expect(t, 200, ""); liked.Data["likeCount"] != float64(1) {
			t.Fatalf("like: %v", liked.Data)
		}
	}
	if mine := a.Call("GET", "/posts/"+id, friend.Access, nil).Expect(t, 200, "").Data["post"].(map[string]any); mine["likedByMe"] != true {
		t.Fatalf("likedByMe: %v", mine)
	}
	if unliked := a.Call("DELETE", "/posts/"+id+"/like", friend.Access, nil).Expect(t, 200, ""); unliked.Data["likeCount"] != float64(0) {
		t.Fatalf("unlike: %v", unliked.Data)
	}

	comment := a.Call("POST", "/posts/"+id+"/comments", friend.Access, map[string]any{"body": "Nice!"}).Expect(t, 201, "").Data["comment"].(map[string]any)
	inbox := a.Call("GET", "/me/notifications", fan.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(inbox) != 1 || inbox[0].(map[string]any)["kind"] != "post_comment" || inbox[0].(map[string]any)["body"] != "Friend Person commented: Nice!" {
		t.Fatalf("the author's inbox: %v", inbox)
	}
	// Commenting on your own post tells nobody.
	a.Call("POST", "/posts/"+id+"/comments", fan.Access, map[string]any{"body": "thanks"}).Expect(t, 201, "")
	if n := len(a.Call("GET", "/me/notifications", fan.Access, nil).Expect(t, 200, "").Data["items"].([]any)); n != 1 {
		t.Fatalf("%d notifications", n)
	}
	comments := a.Call("GET", "/posts/"+id+"/comments", host.Access, nil).Expect(t, 200, "").Data["comments"].([]any)
	if len(comments) != 2 || comments[0].(map[string]any)["body"] != "Nice!" {
		t.Fatalf("comments: %v", comments)
	}

	// Comments: the commenter, the post's author or the host may remove one.
	a.Call("DELETE", "/posts/"+id+"/comments/"+comment["id"].(string), host.Access, nil).Expect(t, 200, "")
	other := a.Call("POST", "/posts/"+id+"/comments", host.Access, map[string]any{"body": "hello"}).Expect(t, 201, "").Data["comment"].(map[string]any)
	a.Call("DELETE", "/posts/"+id+"/comments/"+other["id"].(string), friend.Access, nil).Expect(t, 404, "COMMENT_NOT_FOUND")
	if count := a.Call("GET", "/posts/"+id, fan.Access, nil).Expect(t, 200, "").Data["post"].(map[string]any)["commentCount"]; count != float64(2) {
		t.Fatalf("comment count %v", count)
	}

	// Posts: only the author edits; the author or the host deletes.
	a.Call("PATCH", "/posts/"+id, friend.Access, map[string]any{"caption": "mine now"}).Expect(t, 404, "POST_NOT_FOUND")
	a.Call("PATCH", "/posts/"+id, fan.Access, map[string]any{"caption": ""}).Expect(t, 400, "VALIDATION_FAILED")
	if edited := a.Call("PATCH", "/posts/"+id, fan.Access, map[string]any{"caption": "Look at this"}).Expect(t, 200, "").Data["post"].(map[string]any); edited["editedAt"] == nil {
		t.Fatalf("edit: %v", edited)
	}
	a.Call("DELETE", "/posts/"+id, friend.Access, nil).Expect(t, 404, "POST_NOT_FOUND")
	a.Call("DELETE", "/posts/"+id, host.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/posts/"+id, fan.Access, nil).Expect(t, 404, "POST_NOT_FOUND")
}

func TestPostsGoAfterFourteenDaysAndBlocksHideThem(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	blocker := a.SignUp("Blocker")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	attend(t, a, e, blocker)
	old := post(t, a, fan, e, map[string]any{"caption": "old"}).Expect(t, 201, "").Data["post"].(map[string]any)["id"].(string)
	post(t, a, fan, e, map[string]any{"caption": "new"}).Expect(t, 201, "")

	a.Pool.Exec(context.Background(), "UPDATE event_posts SET created_at = now() - interval '15 days' WHERE id = $1", old)
	posts := a.Call("GET", "/events/"+e.id+"/feed", host.Access, nil).Expect(t, 200, "").Data["posts"].([]any)
	if len(posts) != 1 || posts[0].(map[string]any)["caption"] != "new" {
		t.Fatalf("an expired post still shows: %v", posts)
	}
	if _, err := a.Feed.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	var left int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM event_posts WHERE id = $1", old).Scan(&left)
	if left != 0 {
		t.Fatal("the cleanup kept an expired post")
	}

	a.Call("POST", "/people/"+fan.UserID+"/block", blocker.Access, nil).Expect(t, 200, "")
	if posts := a.Call("GET", "/events/"+e.id+"/feed", blocker.Access, nil).Expect(t, 200, "").Data["posts"].([]any); len(posts) != 0 {
		t.Fatalf("a blocked person's posts show: %v", posts)
	}
}

func TestDeletingAnAccountRemovesTheirPostsCommentsAndLikes(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	gone := a.SignUp("Gone")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	// Door staff take part without a ticket, which would block deleting the account.
	a.Call("POST", "/events/"+e.id+"/staff", host.Access, map[string]any{"userId": gone.UserID}).Expect(t, 200, "")
	theirs := post(t, a, gone, e, map[string]any{"caption": "mine"}).Expect(t, 201, "").Data["post"].(map[string]any)["id"].(string)
	fans := post(t, a, fan, e, map[string]any{"caption": "fan's"}).Expect(t, 201, "").Data["post"].(map[string]any)["id"].(string)
	a.Call("PUT", "/posts/"+fans+"/like", gone.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/posts/"+fans+"/comments", gone.Access, map[string]any{"body": "great"}).Expect(t, 201, "")
	a.Call("POST", "/posts/"+fans+"/comments", host.Access, map[string]any{"body": "agreed"}).Expect(t, 201, "")

	a.Call("POST", "/me/deletion/code", gone.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/me/deletion", gone.Access, map[string]any{"code": a.Outbox.Code(t, gone.Email)}).Expect(t, 200, "")

	a.Call("GET", "/posts/"+theirs, fan.Access, nil).Expect(t, 404, "POST_NOT_FOUND")
	left := a.Call("GET", "/posts/"+fans, fan.Access, nil).Expect(t, 200, "").Data["post"].(map[string]any)
	if left["likeCount"] != float64(0) || left["commentCount"] != float64(1) {
		t.Fatalf("counts after deletion: %v", left)
	}
}

func TestFilesLeaveCloudinaryWhenTheyreNotNeeded(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	publicIDOf := func(permission map[string]any) string {
		return permission["fields"].(map[string]any)["public_id"].(string)
	}

	// A file that fails its check is removed, not left as free storage.
	tooBig := a.Call("POST", "/uploads", fan.Access, map[string]any{"purpose": "post_media", "kind": "image"}).Expect(t, 201, "").Data
	a.Cloudinary.Upload(tooBig, "image", "jpg", 16<<20)
	post(t, a, fan, e, map[string]any{"uploadIds": []string{tooBig["uploadId"].(string)}}).Expect(t, 400, "UPLOAD_TOO_LARGE")

	// A deleted post's photo goes too.
	photo := a.Call("POST", "/uploads", fan.Access, map[string]any{"purpose": "post_media", "kind": "image"}).Expect(t, 201, "").Data
	a.Cloudinary.Upload(photo, "image", "jpg", 1<<20)
	id := post(t, a, fan, e, map[string]any{"uploadIds": []string{photo["uploadId"].(string)}}).Expect(t, 201, "").Data["post"].(map[string]any)["id"].(string)
	a.Call("DELETE", "/posts/"+id, fan.Access, nil).Expect(t, 200, "")

	if _, err := a.Uploads.EmptyTrash(context.Background()); err != nil {
		t.Fatal(err)
	}
	deleted := a.Cloudinary.Deleted()
	for _, want := range []string{publicIDOf(tooBig), publicIDOf(photo)} {
		if !slices.Contains(deleted, want) {
			t.Fatalf("%s wasn't deleted from Cloudinary (deleted: %v)", want, deleted)
		}
	}
}
