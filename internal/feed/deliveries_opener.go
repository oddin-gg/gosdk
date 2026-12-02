package feed

import (
	"context"

	amqp "github.com/rabbitmq/amqp091-go"
)

// DeliveriesOpener opens every channel of a consumer over the same deliveries, with no
// AMQP channel behind them: the packages above drive a real consumer with it, and what
// it wires to a session, without a broker.
type DeliveriesOpener struct {
	Deliveries <-chan amqp.Delivery
}

// CreateChannel is the deliveries, and no channel.
func (o DeliveriesOpener) CreateChannel(context.Context, []string, string, int) (<-chan amqp.Delivery, amqpChannel, error) {
	return o.Deliveries, nil, nil
}
