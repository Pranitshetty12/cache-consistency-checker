package proxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/pgwire"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/sqlinfo"
)

const maxReply = 4 << 20

// PGProxy forwards a subset of the Postgres protocol to one database.
type PGProxy struct {
	base
	server   string
	database string
}

// NewPG starts a Postgres proxy on listen in front of server. Only database may be used.
func NewPG(listen, server, database string) (*PGProxy, error) {
	p := &PGProxy{server: server, database: database}
	return p, p.start(Postgres, listen, p.handle)
}

type pgStmt struct {
	sql  string
	info sqlinfo.Info
}

type pgConn struct {
	*PGProxy
	p       *pair
	cr      *bufio.Reader // from client
	sr      *bufio.Reader // from server
	pid     int
	inTx    bool
	strict  bool // the transaction is above READ COMMITTED
	txWrite []string
	stmts   map[string]pgStmt
	portals map[string]pgBound
}

type pgBound struct {
	stmt   pgStmt
	params [][]byte
}

// unit is everything up to one Sync, or one simple Query.
type unit struct {
	msgs []pgwire.Message
	err  error
}

func (x *PGProxy) handle(p *pair) {
	c := &pgConn{PGProxy: x, p: p, cr: bufio.NewReaderSize(p.client, 16<<10), stmts: map[string]pgStmt{}, portals: map[string]pgBound{}}
	if !c.startup() {
		return
	}
	p.ready(&x.base)
	units := make(chan unit, 64)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(units)
		for {
			u := c.readUnit()
			if u.err != nil && !errors.Is(u.err, pgwire.ErrProtocol) {
				p.once.Do(func() { close(p.gone) })
				return
			}
			select {
			case units <- u:
			case <-done:
				return
			}
			if u.err != nil {
				return
			}
		}
	}()
	for u := range units {
		if u.err != nil {
			c.reject(u.err.Error())
			return
		}
		if !c.one(u) {
			return
		}
	}
}

func (c *pgConn) reject(msg string) {
	c.Gate().Rejected(Postgres, msg)
	c.send(pgwire.ErrorMessage("FATAL", "0A000", "ccc: "+msg))
}

func (c *pgConn) send(m pgwire.Message) bool {
	_, err := c.p.client.Write(m.Encode())
	return err == nil
}

// startup relays authentication. It returns true when the session is ready.
func (c *pgConn) startup() bool {
	var s pgwire.Startup
	for tries := 0; ; tries++ {
		var err error
		if s, err = pgwire.ReadStartup(c.cr); err != nil {
			if errors.Is(err, pgwire.ErrProtocol) {
				c.reject(err.Error())
			}
			return false
		}
		if s.Code != pgwire.CodeSSL && s.Code != pgwire.CodeGSSENC {
			break
		}
		if _, err := c.p.client.Write([]byte{'N'}); err != nil || tries > 2 {
			return false
		}
	}
	if s.Code == pgwire.CodeCancel {
		c.Gate().Rejected(Postgres, "query cancellation is not supported")
		return false
	}
	if s.Code>>16 != 3 {
		c.reject(fmt.Sprintf("protocol version %d.%d is not supported", s.Code>>16, s.Code&0xffff))
		return false
	}
	db := s.Params["database"]
	if db == "" {
		db = s.Params["user"]
	}
	if db != c.database {
		c.reject(fmt.Sprintf("database %q was not created by the checker", db))
		return false
	}
	if s.Params["replication"] != "" {
		c.reject("replication connections are not supported")
		return false
	}
	if !c.dial(c.p, c.server) {
		return false
	}
	c.sr = bufio.NewReaderSize(c.p.server, 16<<10)
	if _, err := c.p.server.Write(s.Raw); err != nil {
		c.serverLost(c.p, err)
		return false
	}
	for {
		m, err := pgwire.ReadMessage(c.sr)
		if err != nil {
			c.serverLost(c.p, eof(err))
			return false
		}
		if !c.send(m) {
			return false
		}
		switch m.Type {
		case 'R':
			code, err := pgwire.AuthCode(m.Body)
			if err != nil {
				return false
			}
			if code == 0 || code == 12 {
				continue
			}
			if code != 3 && code != 5 && code != 10 && code != 11 {
				c.reject(fmt.Sprintf("authentication method %d is not supported", code))
				return false
			}
			pw, err := pgwire.ReadMessage(c.cr)
			if err != nil || pw.Type != 'p' {
				return false
			}
			if _, err := c.p.server.Write(pw.Encode()); err != nil {
				return false
			}
		case 'K':
			if c.pid, err = pgwire.BackendPID(m.Body); err != nil {
				return false
			}
		case 'E':
			return false
		case 'Z':
			return true
		}
	}
}

func eof(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (c *pgConn) readUnit() unit {
	var u unit
	for {
		m, err := pgwire.ReadMessage(c.cr)
		if err != nil {
			if err == io.EOF && len(u.msgs) > 0 {
				err = io.ErrUnexpectedEOF
			}
			return unit{err: err}
		}
		switch m.Type {
		case 'Q', 'X':
			if len(u.msgs) > 0 {
				return unit{err: fmt.Errorf("%w: message %q inside an extended query", pgwire.ErrProtocol, m.Type)}
			}
			u.msgs = []pgwire.Message{m}
			return u
		case 'P', 'B', 'D', 'E', 'C':
			if u.msgs = append(u.msgs, m); len(u.msgs) > 256 {
				return unit{err: fmt.Errorf("%w: too many messages before Sync", pgwire.ErrProtocol)}
			}
		case 'S':
			u.msgs = append(u.msgs, m)
			return u
		default:
			return unit{err: fmt.Errorf("%w: message type %q is not supported", pgwire.ErrProtocol, m.Type)}
		}
	}
}

// analyze updates prepared statements and returns the statement the unit executes, if any.
func (c *pgConn) analyze(u unit) (run *pgBound, err error) {
	known := func(sql string) (pgStmt, error) {
		in := sqlinfo.Analyze(sql)
		if in.Kind == sqlinfo.Unsupported {
			return pgStmt{}, unsup("SQL: %s", in.Reason)
		}
		return pgStmt{sql, in}, nil
	}
	for _, m := range u.msgs {
		switch m.Type {
		case 'Q':
			sql, err := pgwire.Query(m.Body)
			if err != nil {
				return nil, err
			}
			st, err := known(sql)
			if err != nil {
				return nil, err
			}
			return &pgBound{stmt: st}, nil
		case 'P':
			name, sql, err := pgwire.Parse(m.Body)
			if err != nil {
				return nil, err
			}
			st, err := known(sql)
			if err != nil {
				return nil, err
			}
			if len(c.stmts) >= 4096 {
				return nil, unsup("more than 4096 prepared statements")
			}
			c.stmts[name] = st
		case 'B':
			b, err := pgwire.ParseBind(m.Body)
			if err != nil {
				return nil, err
			}
			st, ok := c.stmts[b.Statement]
			if !ok {
				return nil, unsup("Bind of a statement the proxy has not seen")
			}
			c.portals[b.Portal] = pgBound{st, b.Params}
		case 'E':
			portal, maxRows, err := pgwire.Execute(m.Body)
			if err != nil {
				return nil, err
			}
			if maxRows != 0 {
				return nil, unsup("Execute with a row limit")
			}
			if run != nil {
				return nil, unsup("more than one Execute before Sync")
			}
			b, ok := c.portals[portal]
			if !ok {
				return nil, unsup("Execute of a portal the proxy has not seen")
			}
			run = &b
		case 'C':
			kind, name, err := pgwire.Target(m.Body)
			if err != nil {
				return nil, err
			}
			if kind == 'S' {
				delete(c.stmts, name)
			} else {
				delete(c.portals, name)
			}
		case 'D':
			if _, _, err := pgwire.Target(m.Body); err != nil {
				return nil, err
			}
		}
	}
	return run, nil
}

func (c *pgConn) one(u unit) bool {
	if u.msgs[0].Type == 'X' {
		c.p.server.Write(u.msgs[0].Encode())
		return false
	}
	b, err := c.analyze(u)
	if err != nil {
		c.reject(err.Error())
		return false
	}
	var out []byte
	exec := func() (Reply, error) {
		var r Reply
		var err error
		r, out, err = c.exchange(u)
		return r, err
	}
	if b == nil || b.stmt.info.Kind == sqlinfo.Empty || b.stmt.info.Kind == sqlinfo.Begin || b.stmt.info.Kind == sqlinfo.Savepoint {
		// Nothing here can be seen by another connection, so there is nothing to schedule.
		c.touch()
		defer c.touch()
		r, err := exec()
		if err != nil {
			c.serverLost(c.p, err)
			return false
		}
		if b != nil && b.stmt.info.Kind == sqlinfo.Begin && !r.Err && !c.inTx {
			c.strict, c.txWrite = b.stmt.info.Isolation, nil
		}
		c.inTx = r.InTx
		return c.write(out)
	}
	op := c.op(b)
	ok := c.run(c.p, op, exec2(func() (Reply, error) {
		if op.Probe != "" {
			if err := c.probe(op); err != nil {
				return Reply{}, err
			}
		}
		return exec()
	}, c, b))
	return ok && c.write(out)
}

// exec2 tracks the transaction after the statement ran.
func exec2(exec func() (Reply, error), c *pgConn, b *pgBound) func() (Reply, error) {
	return func() (Reply, error) {
		r, err := exec()
		if err != nil {
			return r, err
		}
		c.inTx = r.InTx
		if !c.inTx {
			c.strict, c.txWrite = false, nil
		} else if !r.Err {
			c.txWrite = append(c.txWrite, b.stmt.info.Writes...)
		}
		return r, nil
	}
}

func (c *pgConn) op(b *pgBound) *Op {
	in := b.stmt.info
	op := &Op{Verb: in.Verb, InTx: c.inTx, PID: c.pid, Snapshot: c.strict, Nondet: in.Nondet, Text: strings.Join(strings.Fields(b.stmt.sql), " ")}
	for i, p := range b.params {
		if i == 0 {
			op.Text += " ["
		} else {
			op.Text += ", "
		}
		op.Text += pgwire.Render(p)
		if i == len(b.params)-1 {
			op.Text += "]"
		}
	}
	op.Reads = append([]string(nil), in.Reads...)
	op.Writes = append([]string(nil), in.Writes...)
	switch in.Kind {
	case sqlinfo.Commit, sqlinfo.Rollback:
		op.Writes = append(op.Writes, c.txWrite...)
		op.Commit = in.Kind == sqlinfo.Commit && len(c.txWrite) > 0
	case sqlinfo.Write:
		op.Commit = !c.inTx
	case sqlinfo.Read:
		op.Commit = !c.inTx && len(in.Writes) > 0 && in.Writes[0] == sqlinfo.All
	}
	if c.strict { // a snapshot depends on every commit before it
		op.Reads = []string{sqlinfo.All}
	}
	return op
}

func (c *pgConn) write(b []byte) bool {
	_, err := c.p.client.Write(b)
	return err == nil
}

// probe reads values inside the app's transaction. A failed transaction yields no values.
func (c *pgConn) probe(op *Op) error {
	if _, err := c.p.server.Write(pgwire.Message{Type: 'Q', Body: append([]byte(op.Probe), 0)}.Encode()); err != nil {
		return err
	}
	for {
		m, err := pgwire.ReadMessage(c.sr)
		if err != nil {
			return eof(err)
		}
		switch m.Type {
		case 'D':
			cols, err := pgwire.Columns(m.Body)
			if err != nil {
				return err
			}
			for _, b := range cols {
				var v *string
				if b != nil {
					s := string(b)
					v = &s
				}
				op.Probed = append(op.Probed, v)
			}
		case 'E':
			op.Probed = nil
		case 'Z':
			return nil
		}
	}
}

// exchange sends the unit and collects the reply up to ReadyForQuery.
func (c *pgConn) exchange(u unit) (Reply, []byte, error) {
	var req []byte
	for _, m := range u.msgs {
		req = append(req, m.Encode()...)
	}
	if _, err := c.p.server.Write(req); err != nil {
		return Reply{}, nil, err
	}
	var r Reply
	var out []byte
	var parts []string
	for {
		m, err := pgwire.ReadMessage(c.sr)
		if err != nil {
			return r, nil, eof(err)
		}
		out = append(out, m.Encode()...)
		if len(out) > maxReply {
			return r, nil, fmt.Errorf("%w: reply larger than %d bytes", pgwire.ErrProtocol, maxReply)
		}
		switch m.Type {
		case 'D':
			row, err := pgwire.DataRow(m.Body)
			if err != nil {
				return r, nil, err
			}
			if len(parts) < 50 {
				parts = append(parts, "("+strings.Join(row, ", ")+")")
			}
		case 'C':
			parts = append(parts, pgwire.CString(m.Body))
		case 'E':
			f, err := pgwire.Fields(m.Body)
			if err != nil {
				return r, nil, err
			}
			r.Err = true
			parts = append(parts, "ERROR "+f['C']+": "+f['M'])
		case 'G', 'H', 'W', 's':
			return r, nil, fmt.Errorf("%w: unexpected reply %q", pgwire.ErrProtocol, m.Type)
		case 'Z':
			if len(m.Body) != 1 {
				return r, nil, fmt.Errorf("%w: bad ReadyForQuery", pgwire.ErrProtocol)
			}
			r.InTx = m.Body[0] != 'I'
			r.Text = strings.Join(parts, " ")
			return r, out, nil
		}
	}
}
