package integration

import (
	"io"
	"os"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"siprec-server/pkg/config"
	"siprec-server/pkg/messaging"
)

// TestAMQPPublishWithConfirm needs a real broker, given as host:port in AMQP_TEST_HOST.
func TestAMQPPublishWithConfirm(t *testing.T) {
	host := os.Getenv("AMQP_TEST_HOST")
	if host == "" {
		t.Skip("AMQP_TEST_HOST not set")
	}

	conn, err := amqp.Dial("amqp://guest:guest@" + host + "/")
	require.NoError(t, err)
	defer conn.Close()
	ch, err := conn.Channel()
	require.NoError(t, err)
	queue, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	pool := messaging.NewAMQPPool(logger, &config.AMQPConfig{
		Hosts:              []string{host},
		Username:           "guest",
		Password:           "guest",
		VirtualHost:        "/",
		MaxConnections:     1,
		MaxChannelsPerConn: 5,
		ConnectionTimeout:  5 * time.Second,
		Heartbeat:          10 * time.Second,
		PublishConfirm:     true,
		PublishTimeout:     2 * time.Second,
		MessageTTL:         time.Minute,
	})
	require.NoError(t, pool.Initialize())

	// More publishes than channels, so every pooled channel is reused.
	const workers, perWorker = 5, 20
	errs := make(chan error, workers*perWorker)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				errs <- pool.PublishWithConfirm("", queue.Name, []byte(`{}`), nil)
			}
		}()
	}
	wg.Wait()
	close(errs)

	failed := 0
	for err := range errs {
		if err != nil {
			failed++
			t.Log(err)
		}
	}
	require.Zero(t, failed, "publishes reported as failed")

	queue, err = ch.QueueDeclarePassive(queue.Name, false, true, true, false, nil)
	require.NoError(t, err)
	require.Equal(t, workers*perWorker, queue.Messages)

	// The broker closes a channel that publishes to a missing exchange. Closed
	// channels must not be reused.
	for i := 0; i < 5; i++ {
		require.Error(t, pool.PublishWithConfirm("missing-exchange", "", []byte(`{}`), nil))
	}
	for i := 0; i < 10; i++ {
		require.NoError(t, pool.PublishWithConfirm("", queue.Name, []byte(`{}`), nil))
	}
}
