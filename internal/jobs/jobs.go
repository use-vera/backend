// Package jobs is the background queue. A job is inserted in the same
// database transaction as the change that needs it, so it can't be lost if
// the request fails, and can't run for a change that was rolled back.
package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/secure"
)

const sealContext = "jobs.send_email"

// SendEmailArgs carries one email. The message is sealed with the field
// cipher: job rows are kept after they finish, and an email can hold a
// sign-in code, which must not sit readable in the database.
type SendEmailArgs struct {
	Sealed string `json:"sealed"`
}

func (SendEmailArgs) Kind() string { return "send_email" }

type Queue struct {
	client *river.Client[pgx.Tx]
	cipher *secure.FieldCipher
}

// NewQueue returns a queue that can only add jobs. The API uses this.
func NewQueue(pool *pgxpool.Pool, cipher *secure.FieldCipher) (*Queue, error) {
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	if err != nil {
		return nil, fmt.Errorf("jobs: creating queue client: %w", err)
	}
	return &Queue{client: client, cipher: cipher}, nil
}

// EnqueueEmail queues an email inside tx.
func (q *Queue) EnqueueEmail(ctx context.Context, tx pgx.Tx, message mail.Message) error {
	encoded, err := json.Marshal(message)
	if err != nil {
		return err
	}
	sealed, err := q.cipher.Encrypt(string(encoded), sealContext)
	if err != nil {
		return err
	}
	if _, err := q.client.InsertTx(ctx, tx, SendEmailArgs{Sealed: sealed}, nil); err != nil {
		return fmt.Errorf("jobs: queueing email: %w", err)
	}
	return nil
}

// EnqueueEmails queues many emails inside tx in one round trip, for
// messages to everyone holding tickets for an event.
func (q *Queue) EnqueueEmails(ctx context.Context, tx pgx.Tx, messages []mail.Message) error {
	if len(messages) == 0 {
		return nil
	}
	params := make([]river.InsertManyParams, 0, len(messages))
	for _, message := range messages {
		encoded, err := json.Marshal(message)
		if err != nil {
			return err
		}
		sealed, err := q.cipher.Encrypt(string(encoded), sealContext)
		if err != nil {
			return err
		}
		params = append(params, river.InsertManyParams{Args: SendEmailArgs{Sealed: sealed}})
	}
	if _, err := q.client.InsertManyTx(ctx, tx, params); err != nil {
		return fmt.Errorf("jobs: queueing %d emails: %w", len(messages), err)
	}
	return nil
}

type sendEmailWorker struct {
	river.WorkerDefaults[SendEmailArgs]
	mailer mail.Mailer
	cipher *secure.FieldCipher
}

func (w *sendEmailWorker) Work(ctx context.Context, job *river.Job[SendEmailArgs]) error {
	opened, err := w.cipher.Decrypt(job.Args.Sealed, sealContext)
	if err != nil {
		// Retrying can't fix a payload that won't open.
		return river.JobCancel(fmt.Errorf("jobs: opening email payload: %w", err))
	}
	var message mail.Message
	if err := json.Unmarshal([]byte(opened), &message); err != nil {
		return river.JobCancel(fmt.Errorf("jobs: decoding email payload: %w", err))
	}
	// A send that timed out after Resend took it is retried; the key makes
	// the retry a no-op there instead of a second email.
	message.IdempotencyKey = fmt.Sprintf("vera-email-%d", job.ID)
	return w.mailer.Send(ctx, message)
}

// SendPushArgs names stored notifications to push. Only ids travel in the
// job; the worker reads the rest from the notifications table.
type SendPushArgs struct {
	NotificationIDs []string `json:"notificationIds"`
}

func (SendPushArgs) Kind() string { return "send_push" }

// InsertOpts gives up after a few tries: a push that late is stale, and the
// inbox still has the notification.
func (SendPushArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 4} }

// EnqueuePush queues the push for notifications stored in tx.
func (q *Queue) EnqueuePush(ctx context.Context, tx pgx.Tx, notificationIDs []string) error {
	if len(notificationIDs) == 0 {
		return nil
	}
	if _, err := q.client.InsertTx(ctx, tx, SendPushArgs{NotificationIDs: notificationIDs}, nil); err != nil {
		return fmt.Errorf("jobs: queueing push: %w", err)
	}
	return nil
}

// Pusher delivers stored notifications to phones.
type Pusher interface {
	Deliver(ctx context.Context, notificationIDs []string) error
}

type sendPushWorker struct {
	river.WorkerDefaults[SendPushArgs]
	pusher Pusher
}

func (w *sendPushWorker) Work(ctx context.Context, job *river.Job[SendPushArgs]) error {
	return w.pusher.Deliver(ctx, job.Args.NotificationIDs)
}

// EmergencyAlertArgs names a message to everyone at an event: an
// emergency alert or an update on one. It has its own queue, so nothing
// else the worker is doing can hold it up.
type EmergencyAlertArgs struct {
	BroadcastID string `json:"broadcastId"`
}

func (EmergencyAlertArgs) Kind() string { return "emergency_alert" }

const safetyQueue = "safety"

// InsertOpts keeps trying for a while; the worker's sweep catches anything
// that still hasn't gone.
func (EmergencyAlertArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: safetyQueue, MaxAttempts: 10}
}

// EnqueueEmergencyAlert queues a message written in tx, to go once tx commits.
func (q *Queue) EnqueueEmergencyAlert(ctx context.Context, tx pgx.Tx, broadcastID string) error {
	if _, err := q.client.InsertTx(ctx, tx, EmergencyAlertArgs{BroadcastID: broadcastID}, nil); err != nil {
		return fmt.Errorf("jobs: queueing emergency alert: %w", err)
	}
	return nil
}

// Alerter sends a message to everyone at an event.
type Alerter interface {
	SendAlert(ctx context.Context, broadcastID string) error
}

type emergencyAlertWorker struct {
	river.WorkerDefaults[EmergencyAlertArgs]
	alerter Alerter
}

func (w *emergencyAlertWorker) Work(ctx context.Context, job *river.Job[EmergencyAlertArgs]) error {
	return w.alerter.SendAlert(ctx, job.Args.BroadcastID)
}

// Periodic is housekeeping that runs on a timer, such as storing the next
// dates of repeating events.
type Periodic struct {
	Name  string
	Every time.Duration
	Run   func(ctx context.Context) error
}

// PeriodicArgs names which Periodic to run. Unique per name while waiting,
// so a slow run never piles up copies of itself.
type PeriodicArgs struct {
	Name string `json:"name"`
}

func (PeriodicArgs) Kind() string { return "periodic" }

type periodicWorker struct {
	river.WorkerDefaults[PeriodicArgs]
	tasks map[string]Periodic
}

func (w *periodicWorker) Work(ctx context.Context, job *river.Job[PeriodicArgs]) error {
	task, ok := w.tasks[job.Args.Name]
	if !ok {
		return river.JobCancel(fmt.Errorf("jobs: no periodic task called %q", job.Args.Name))
	}
	return task.Run(ctx)
}

// NewRunner returns the client that works jobs. Only the worker process
// starts one, so scaling the API never runs a job twice.
func NewRunner(pool *pgxpool.Pool, cipher *secure.FieldCipher, mailer mail.Mailer, pusher Pusher, alerter Alerter, periodic ...Periodic) (*river.Client[pgx.Tx], error) {
	workers := river.NewWorkers()
	if err := river.AddWorkerSafely(workers, &sendEmailWorker{mailer: mailer, cipher: cipher}); err != nil {
		return nil, err
	}
	if err := river.AddWorkerSafely(workers, &sendPushWorker{pusher: pusher}); err != nil {
		return nil, err
	}
	if err := river.AddWorkerSafely(workers, &emergencyAlertWorker{alerter: alerter}); err != nil {
		return nil, err
	}
	tasks := map[string]Periodic{}
	var schedule []*river.PeriodicJob
	for _, task := range periodic {
		tasks[task.Name] = task
		name := task.Name
		schedule = append(schedule, river.NewPeriodicJob(
			river.PeriodicInterval(task.Every),
			func() (river.JobArgs, *river.InsertOpts) {
				return PeriodicArgs{Name: name}, &river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
					rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
				}}}
			},
			&river.PeriodicJobOpts{RunOnStart: true},
		))
	}
	if err := river.AddWorkerSafely(workers, &periodicWorker{tasks: tasks}); err != nil {
		return nil, err
	}
	return river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:       map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 20}, safetyQueue: {MaxWorkers: 5}},
		Workers:      workers,
		PeriodicJobs: schedule,
	})
}
