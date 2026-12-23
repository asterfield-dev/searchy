package bot

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"

	"searchy/internal/core"
	vidobridge "searchy/internal/vido"
)

// fakePostgres speaks enough of the simple query protocol to stand in for the
// shared core database. answer gets each statement, arguments inlined, and
// returns one row of text values ("" is NULL), no row, or an error.
type fakePostgres struct {
	url    string
	answer func(sql string) ([]string, error)
	closed chan struct{} // unblocks statements that hang until the test ends

	mu         sync.Mutex
	statements []string
}

var errHang = errors.New("never answer")

func newFakePostgres(t *testing.T, answer func(sql string) ([]string, error)) *fakePostgres {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	db := &fakePostgres{
		url:    "postgres://u:p@" + listener.Addr().String() + "/core?sslmode=disable&default_query_exec_mode=simple_protocol",
		answer: answer, closed: make(chan struct{}),
	}
	t.Cleanup(func() {
		close(db.closed)
		_ = listener.Close()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go db.serve(conn)
		}
	}()
	return db
}

func (db *fakePostgres) serve(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for backend.Flush() == nil {
		message, err := backend.Receive()
		if err != nil {
			return
		}
		query, ok := message.(*pgproto3.Query)
		if !ok {
			return
		}
		if strings.TrimSpace(query.String) == "-- ping" {
			backend.Send(&pgproto3.EmptyQueryResponse{})
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			continue
		}
		db.mu.Lock()
		db.statements = append(db.statements, query.String)
		db.mu.Unlock()
		row, err := db.answer(query.String)
		switch {
		case errors.Is(err, errHang):
			<-db.closed
			return
		case err != nil:
			backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: err.Error()})
		case row != nil:
			fields := make([]pgproto3.FieldDescription, len(row))
			values := make([][]byte, len(row))
			for i, value := range row {
				fields[i] = pgproto3.FieldDescription{Name: []byte("c"), DataTypeOID: pgtype.TextOID, DataTypeSize: -1, TypeModifier: -1}
				switch value {
				case "":
				case "true", "false":
					fields[i].DataTypeOID = pgtype.BoolOID
					values[i] = []byte(value[:1])
				case "{}":
					fields[i].DataTypeOID = pgtype.TextArrayOID
					values[i] = []byte(value)
				default:
					if strings.Trim(value, "0123456789") == "" {
						fields[i].DataTypeOID = pgtype.Int8OID
					}
					values[i] = []byte(value)
				}
			}
			backend.Send(&pgproto3.RowDescription{Fields: fields})
			backend.Send(&pgproto3.DataRow{Values: values})
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		default:
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// count reports how many statements so far contain part.
func (db *fakePostgres) count(part string) int {
	db.mu.Lock()
	defer db.mu.Unlock()
	n := 0
	for _, statement := range db.statements {
		if strings.Contains(statement, part) {
			n++
		}
	}
	return n
}

func (db *fakePostgres) bridge(t *testing.T) *vidobridge.Bridge {
	t.Helper()
	bridge, err := vidobridge.Open(context.Background(), db.url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bridge.Close)
	return bridge
}

func (db *fakePostgres) core(t *testing.T) *core.Core {
	t.Helper()
	store, err := core.Open(context.Background(), db.url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}
