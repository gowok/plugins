package kafka

import (
	"testing"

	"github.com/ngamux/ngamux"
)

func TestQueueHealthPingsBothClientsWithoutAssignmentReadiness(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	_, adapter, producer := setupKafkaQueue(t, cluster, "orders-health", queueTestTopic)

	status, ok := healthFunc()().(ngamux.Map)
	if !ok {
		t.Fatal("healthFunc() did not return ngamux.Map")
	}
	if len(status) != 1 || status["status"] != "UP" {
		t.Fatalf("queue health = %#v, want only status UP", status)
	}

	adapter.client.Close()
	status, ok = healthFunc()().(ngamux.Map)
	if !ok {
		t.Fatal("healthFunc() did not return ngamux.Map")
	}
	if status["status"] != "DOWN" {
		t.Fatalf("health after consumer Close() = %#v, want DOWN", status)
	}
	assertNoKafkaError(t, producer.Ping(kafkaTestContext(t)))
}
