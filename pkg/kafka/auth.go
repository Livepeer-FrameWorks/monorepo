package kafka

import (
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

// Auth is the SASL/SCRAM-SHA-512 identity a client authenticates to the
// brokers with. Provisioned clusters accept only authenticated clients on
// their SASL listener, and each service's principal is granted only the
// topics and groups it uses. The zero value connects without authentication,
// which only a development broker accepts.
type Auth struct {
	Username string
	Password string
}

// Enabled reports whether the client authenticates.
func (a Auth) Enabled() bool { return a.Username != "" }

func (a Auth) clientOpts() []kgo.Opt {
	if !a.Enabled() {
		return nil
	}
	return []kgo.Opt{kgo.SASL(scram.Auth{User: a.Username, Pass: a.Password}.AsSha512Mechanism())}
}

// ProducerOption configures a KafkaProducer at construction time.
type ProducerOption func(*producerOptions)

type producerOptions struct {
	auth Auth
}

// WithProducerAuth authenticates the producer as a.
func WithProducerAuth(a Auth) ProducerOption {
	return func(o *producerOptions) { o.auth = a }
}

// WithAuth authenticates the consumer as a.
func WithAuth(a Auth) ConsumerOption {
	return func(o *consumerOptions) { o.auth = a }
}
