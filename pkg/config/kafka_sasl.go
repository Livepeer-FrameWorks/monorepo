package config

// KafkaSASL is the principal a service authenticates to Kafka as. A
// provisioned cluster accepts only authenticated clients and grants each
// principal the topics and groups its service uses; the provisioner renders
// both values together with KAFKA_BROKERS on the SASL listener.
type KafkaSASL struct {
	KafkaSASLUsername string `env:"KAFKA_SASL_USERNAME" desc:"SCRAM-SHA-512 principal this service authenticates to Kafka as. Empty connects without authentication, which only a development broker accepts." introduced:"v0.3.18"`
	KafkaSASLPassword string `env:"KAFKA_SASL_PASSWORD" secret:"true" desc:"Password of KAFKA_SASL_USERNAME." introduced:"v0.3.18"`
}
