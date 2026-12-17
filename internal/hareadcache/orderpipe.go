package hareadcache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// One reader per allowed session. Drain only existing demand, never wait to
// fill a group. Sync between customers ends each transaction and discards
// its local role and claims, even when the guard raises an exception.
const (
	orderSessions = 2
	orderBurst    = 8
)

var orderStatements = [...]string{
	"SET LOCAL ROLE authenticated",
	"SELECT set_config('request.method','GET',true), set_config('request.jwt.claims',$1,true)",
	"SELECT sbi_read_guard.require_fresh_replica()",
	"SELECT coalesce(json_agg(o),'[]'::json) FROM (SELECT * FROM public.sbi_orders WHERE customer=$1::uuid ORDER BY placed_at DESC LIMIT 10) o",
}

var orderNames = [...]string{"sbi_auth", "sbi_claims", "sbi_guard", "sbi_recent"}

func prepareOrders(ctx context.Context, conn *pgx.Conn) error {
	if _, err := conn.Exec(ctx, "SET ROLE authenticated"); err != nil {
		return err
	}
	for i, sql := range orderStatements {
		if _, err := conn.Prepare(ctx, orderNames[i], sql); err != nil {
			return err
		}
	}
	_, err := conn.Exec(ctx, "RESET ROLE")
	return err
}

type orderRead struct {
	ctx         context.Context
	sub, claims string
	queued      time.Time
	result      chan orderResult
}
type orderResult struct {
	body []byte
	err  error
}

type orderPipe struct {
	ctx                         context.Context
	cancel                      context.CancelFunc
	queue                       chan orderRead
	workers                     sync.WaitGroup
	flushes, pipelined, expired atomic.Uint64
}

func (n *orderReplica) startPipe(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	p := &orderPipe{ctx: ctx, cancel: cancel, queue: make(chan orderRead, 640)}
	n.pipe = p
	for range orderSessions {
		p.workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case first := <-p.queue:
					group := make([]orderRead, 0, orderBurst)
					group = append(group, first)
					for len(group) < orderBurst && len(p.queue) > 0 {
						select {
						case req := <-p.queue:
							group = append(group, req)
						default:
							// The other session drained the backlog.
							goto send
						}
					}
				send:
					n.flush(group)
				}
			}
		})
	}
}

func (p *orderPipe) read(ctx context.Context, sub, claims string) ([]byte, error) {
	req := orderRead{ctx, sub, claims, time.Now(), make(chan orderResult, 1)}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	case p.queue <- req:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	case res := <-req.result:
		return res.body, res.err
	}
}

func (n *orderReplica) flush(group []orderRead) {
	p := n.pipe
	live := group[:0]
	for _, req := range group {
		if req.ctx.Err() != nil {
			p.expired.Add(1)
			continue
		}
		// A previous batch may have observed a stale replica after this
		// request queued. Return to the picker without issuing more SQL.
		if n.until.Load() > time.Now().UnixNano() {
			req.result <- orderResult{err: errOrderCooling}
			continue
		}
		live = append(live, req)
	}
	if len(live) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, time.Second)
	defer cancel()
	conn, err := n.pool.Acquire(ctx)
	start := time.Now()
	for _, req := range live {
		n.waitUS.Add(uint64(start.Sub(req.queued).Microseconds()))
	}
	var rows [][]byte
	if err == nil {
		p.flushes.Add(1)
		if len(live) > 1 {
			p.pipelined.Add(uint64(len(live)))
		}
		rows, err = pipelineOrders(ctx, conn.Conn().PgConn(), live)
		conn.Release()
		n.queryUS.Add(uint64(time.Since(start).Microseconds()) * uint64(len(live)))
	}
	for i, req := range live {
		res := orderResult{err: err}
		if err == nil {
			res.body = rows[i]
		}
		req.result <- res
	}
}

var errOrderCooling = errors.New("order replica cooling")
var errOrderProtocol = errors.New("unexpected order pipeline result")

func pipelineOrders(ctx context.Context, conn *pgconn.PgConn, group []orderRead) (rows [][]byte, err error) {
	pipe := conn.StartPipeline(ctx)
	defer func() {
		if e := pipe.Close(); err == nil && e != nil {
			rows, err = nil, e
		}
	}()
	for _, req := range group {
		pipe.SendQueryPrepared(orderNames[0], nil, nil, nil)
		pipe.SendQueryPrepared(orderNames[1], [][]byte{[]byte(req.claims)}, nil, nil)
		pipe.SendQueryPrepared(orderNames[2], nil, nil, nil)
		pipe.SendQueryPrepared(orderNames[3], [][]byte{[]byte(req.sub)}, nil, nil)
		pipe.SendPipelineSync()
	}
	if err := pipe.Flush(); err != nil {
		return nil, err
	}
	rows = make([][]byte, len(group))
	for i := range group {
		for j := range orderNames {
			item, err := pipe.GetResults()
			if err != nil {
				return nil, err
			}
			r, ok := item.(*pgconn.ResultReader)
			if !ok {
				return nil, errOrderProtocol
			}
			if j == 3 && r.NextRow() && len(r.Values()) == 1 {
				rows[i] = append([]byte(nil), r.Values()[0]...)
			}
			if _, err := r.Close(); err != nil {
				return nil, err
			}
		}
		end, err := pipe.GetResults()
		if err != nil {
			return nil, err
		}
		if _, ok := end.(*pgconn.PipelineSync); !ok || len(rows[i]) == 0 {
			return nil, errOrderProtocol
		}
	}
	return rows, nil
}
