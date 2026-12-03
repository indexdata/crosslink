package sched_service

import (
	"context"
	"net"
	"net/http"
	"net/textproto"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/app"
	"github.com/indexdata/crosslink/broker/email"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	sched_db "github.com/indexdata/crosslink/broker/scheduler/db"
	sched_service "github.com/indexdata/crosslink/broker/scheduler/service"
	apptest "github.com/indexdata/crosslink/broker/test/apputils"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/stretchr/testify/require"
)

func TestBatchSMTPSendSurvivesLeaseRenewal(t *testing.T) {
	t.Setenv("BATCH_WORKER_LEASE", "1s")
	task := saveEmailBatchRunTask(t)
	task.ActionData.CustomData["includePdf"] = false
	task.ActionData.CustomData["sendEmpty"] = true
	_, err := schedRepo.SaveScheduledTask(appCtx, sched_db.SaveScheduledTaskParams(task))
	require.NoError(t, err)

	pool := schedRepo.(*sched_db.PgSchedRepo).Pool
	prRepo := pr_db.CreatePrRepo(pool, false)
	illRepo := ill_db.CreateIllRepo(pool)
	from := "staff@example.com"
	peer := apptest.CreatePeerWithModeAndVendor(t, illRepo, task.Owner, "", app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{FromEmail: &from}, task.Owner)
	t.Cleanup(func() {
		require.NoError(t, illRepo.DeleteSymbolByPeerId(appCtx, peer.ID))
		require.NoError(t, illRepo.DeletePeer(appCtx, peer.ID))
	})
	template, err := prRepo.SaveTemplate(appCtx, pr_db.SaveTemplateParams{
		ID: uuid.NewString(), Owner: task.Owner, Title: "Pull slips", Purpose: "email",
		Subject: apptest.CreatePgText("Pull slips"), Body: "Pull-slip batch", ContentType: "text",
		Labels: []string{"pullslip-email"}, CreatedAt: apptest.GetNow(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prRepo.DeleteTemplateByIdAndOwner(appCtx, template.ID, task.Owner)) })

	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer listener.Close()
	require.NoError(t, listener.SetDeadline(time.Now().Add(5*time.Second)))
	startBatchTestBus(t, func(bus *events.PostgresEventBus) {
		sender := sched_service.EmailSenderServiceWithClient(prRepo, illRepo, smtpLeaseTestSender{address: listener.Addr().String()}, nil, bus)
		batch := sched_service.NewBatchActionService(bus, prRepo, schedRepo, sender)
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, batch.BatchAction)
	})
	runSavedBatch(t, task.ID, http.StatusAccepted)

	conn, err := listener.Accept()
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(8*time.Second)))
	smtp := textproto.NewConn(conn)
	for _, reply := range []string{"220 localhost", "250 localhost", "250 Sender OK", "250 Recipient OK"} {
		require.NoError(t, smtp.PrintfLine("%s", reply))
		_, err := smtp.ReadLine()
		require.NoError(t, err)
	}
	require.NoError(t, smtp.PrintfLine("354 Send message"))
	_, err = smtp.ReadDotBytes()
	require.NoError(t, err)

	// Hold the final DATA response until the worker has renewed and the
	// deadline in effect while the send was in flight has passed.
	runs, err := app.CreateEventRepo(pool).GetBatchActionEvents(appCtx, task.ID)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	var expires time.Time
	require.NoError(t, pool.QueryRow(appCtx, "SELECT lease_expires_at FROM batch_action_run_event WHERE event_id = $1", runs[0].ID).Scan(&expires))
	require.Eventually(t, func() bool {
		var renewed bool
		err := pool.QueryRow(appCtx, "SELECT lease_expires_at > $2 FROM batch_action_run_event WHERE event_id = $1", runs[0].ID, expires).Scan(&renewed)
		return err == nil && renewed
	}, 3*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		var passed bool
		err := pool.QueryRow(appCtx, "SELECT clock_timestamp() >= $1", expires).Scan(&passed)
		return err == nil && passed
	}, 3*time.Second, 10*time.Millisecond)

	require.NoError(t, smtp.PrintfLine("250 Queued"))
	command, err := smtp.ReadLine()
	require.NoError(t, err)
	require.Equal(t, "QUIT", command)
	require.NoError(t, smtp.PrintfLine("221 Bye"))
	requireBatchEventStatus(t, runs[0].ID, events.EventStatusSuccess)
}

type smtpLeaseTestSender struct {
	email.EmailService
	address string
}

func (s smtpLeaseTestSender) IsReadyToSend() bool { return true }

func (s smtpLeaseTestSender) SendEmailContext(ctx context.Context, from string, to []string, raw []byte) error {
	return (&email.DefaultMailer{}).SendMailContext(ctx, s.address, nil, from, to, raw)
}
