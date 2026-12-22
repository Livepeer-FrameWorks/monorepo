package grpc

import (
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// operatorActionPayload matches an outbox payload that names the action,
// carries no envelope tenant, and holds none of the hidden texts.
type operatorActionPayload struct {
	action string
	hidden []string
}

func (p operatorActionPayload) Match(value driver.Value) bool {
	raw, _ := value.(string)
	event := &ipcpb.ServiceEvent{}
	if protojson.Unmarshal([]byte(raw), event) != nil || event.GetTenantId() != "" || event.GetOperatorActionEvent().GetAction() != p.action {
		return false
	}
	for _, hidden := range p.hidden {
		if strings.Contains(raw, hidden) {
			return false
		}
	}
	return true
}

func expectOperatorAction(mock sqlmock.Sqlmock, resourceType, resourceID, action string, hidden ...string) {
	mock.ExpectQuery("INSERT INTO commodore.service_event_outbox").
		WithArgs(sqlmock.AnyArg(), serviceevents.OperatorAction, sqlmock.AnyArg(), sqlmock.AnyArg(), resourceType, resourceID, operatorActionPayload{action, hidden}).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("event-1"))
}

// The outbox row needs a tenant, the published event must not have one: the
// account it concerns is only in the payload.
func TestOperatorActionNamesTheAccountOnlyInThePayload(t *testing.T) {
	const tenant = "33333333-3333-4333-8333-333333333333"
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectQuery("INSERT INTO commodore.service_event_outbox").
		WithArgs(sqlmock.AnyArg(), serviceevents.OperatorAction, s.systemTenantID.String(), "op-user", "tenant", tenant,
			operatorActionPayload{action: "tenant_suspended"}).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("event-1"))
	err := s.enqueueOperatorActionTx(operatorJWTCtx(), s.db, "tenant", tenant, &ipcpb.OperatorActionEvent{
		Action: "tenant_suspended", TenantId: tenant, ExpiresAt: timestamppb.New(time.Now()),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
