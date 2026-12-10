package kafka_test

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/sirupsen/logrus"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// A broker that requires SASL/SCRAM-SHA-512 accepts the producer, consumer and
// broadcast reader only when they carry the principal's credentials, and the
// principal reaches only what its ACLs grant.
func TestClientsAuthenticateWithSCRAMAndStayWithinTheirACLs(t *testing.T) {
	cluster, clusterErr := kfake.NewCluster(
		kfake.NumBrokers(1),
		kfake.SeedTopics(1, "granted", "other"),
		kfake.EnableSASL(),
		kfake.EnableACLs(),
		kfake.Superuser("SCRAM-SHA-512", "admin", "admin-secret"),
		kfake.User("SCRAM-SHA-512", "svc", "svc-secret",
			kfake.ACL{Allow: true, Resource: kmsg.ACLResourceTypeTopic, Name: "granted", Pattern: kmsg.ACLResourcePatternTypeLiteral, Operation: kmsg.ACLOperationAll},
			kfake.ACL{Allow: true, Resource: kmsg.ACLResourceTypeGroup, Name: "svc-group", Pattern: kmsg.ACLResourcePatternTypeLiteral, Operation: kmsg.ACLOperationAll},
		),
	)
	if clusterErr != nil {
		t.Fatal(clusterErr)
	}
	t.Cleanup(cluster.Close)
	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)
	brokers := cluster.ListenAddrs()
	svc := kafka.Auth{Username: "svc", Password: "svc-secret"}

	produce := func(auth kafka.Auth, topic string) error {
		producer, err := kafka.NewKafkaProducer(brokers, topic, "test", logger, kafka.WithProducerAuth(auth))
		if err != nil {
			return err
		}
		defer func() { _ = producer.Close() }()
		return producer.ProduceMessage(topic, nil, []byte("v"), nil)
	}

	if err := produce(kafka.Auth{}, "granted"); err == nil {
		t.Fatal("an unauthenticated producer wrote to a SASL-only broker")
	}
	if err := produce(kafka.Auth{Username: "svc", Password: "wrong"}, "granted"); err == nil {
		t.Fatal("a producer with a wrong password wrote to the broker")
	}
	if err := produce(svc, "other"); err == nil {
		t.Fatal("the principal wrote to a topic its ACLs do not grant")
	}
	if err := produce(svc, "granted"); err != nil {
		t.Fatalf("the principal could not write to its granted topic: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	reader, broadcastErr := kafka.OpenBroadcast(ctx, brokers, []string{"granted"}, "svc", svc)
	if broadcastErr != nil {
		t.Fatalf("the principal could not open a broadcast reader on its granted topic: %v", broadcastErr)
	}
	reader.Close()
	unauthCtx, unauthCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer unauthCancel()
	if reader, err := kafka.OpenBroadcast(unauthCtx, brokers, []string{"granted"}, "anon", kafka.Auth{}); err == nil {
		reader.Close()
		t.Fatal("an unauthenticated broadcast reader listed offsets on a SASL-only broker")
	}

	consumer, err := kafka.NewConsumer(brokers, "svc-group", "test", "svc", logger, kafka.WithAuth(svc))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = consumer.Close() })
}
