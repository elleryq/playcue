package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/bus"
	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/executor/receptor"
	"github.com/elleryq/playcue/internal/jobcontrol"
	"github.com/elleryq/playcue/internal/jobrun"
	"github.com/elleryq/playcue/internal/projectupdate"
	"github.com/elleryq/playcue/internal/scheduler"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/snapshot"
	"github.com/elleryq/playcue/internal/tempdir"
	"github.com/elleryq/playcue/internal/worker"
)

const (
	// cleanupInterval 是負責者刪除過期的 session、token 與超過保留天數的稽核紀錄的間隔。
	cleanupInterval = 10 * time.Minute
	// meshCloseTimeout 是停止時等待 mesh 節點完成釋放的時間。
	meshCloseTimeout = 5 * time.Second
)

// MeshConfig 是 worker 加入 receptor mesh 與執行節點的設定（ADR 0021、0047）。都沒有設定時，worker 不執行 job。
// 路徑的旗標以 -file 結尾：<ENV>_FILE 是讀取檔案內容當作值，不可混淆。
type MeshConfig struct {
	Peers      []string `name:"receptor-peers" help:"Receptor peers to connect to (host:port), such as hop or execution nodes. The worker runs jobs only when the receptor options are set." env:"PLAYCUE_RECEPTOR_PEERS" placeholder:"HOST:PORT"`
	CACert     string   `name:"receptor-ca-cert-file" help:"CA certificate (PEM) that signs the certificates of the mesh." env:"PLAYCUE_RECEPTOR_CA_CERT_FILE" placeholder:"FILE"`
	Cert       string   `name:"receptor-cert-file" help:"Certificate (PEM) of this node. It must contain the node name as the receptor node ID." env:"PLAYCUE_RECEPTOR_CERT_FILE" placeholder:"FILE"`
	Key        string   `name:"receptor-key-file" help:"Private key (PEM) of this node." env:"PLAYCUE_RECEPTOR_KEY_FILE" placeholder:"FILE"`
	SigningKey string   `name:"receptor-signing-key-file" help:"RSA private key (PEM) that signs the work sent to execution nodes." env:"PLAYCUE_RECEPTOR_SIGNING_KEY_FILE" placeholder:"FILE"`
	WorkType   string   `name:"receptor-work-type" help:"Work type that runs 'ansible-runner worker' on the execution nodes." env:"PLAYCUE_RECEPTOR_WORK_TYPE" default:"ansible-runner"`
	DataDir    string   `name:"receptor-data-dir" help:"Directory for the data of running jobs, including injected credentials (default: the system temporary directory)." env:"PLAYCUE_RECEPTOR_DATA_DIR" placeholder:"DIR"`
	Nodes      []string `name:"execution-nodes" help:"Execution nodes: receptor node IDs, optionally with the maximum number of concurrent jobs (exec1=5). All workers must use the same list." env:"PLAYCUE_EXECUTION_NODES" placeholder:"NODE[=N]"`
}

func (c *MeshConfig) enabled() bool {
	return len(c.Peers)+len(c.Nodes) > 0 || c.CACert+c.Cert+c.Key+c.SigningKey+c.DataDir != ""
}

func (c *MeshConfig) nodes() ([]scheduler.Node, error) {
	if len(c.Nodes) == 0 {
		return nil, errors.New("--execution-nodes is required with the receptor options")
	}
	seen := map[string]bool{}
	nodes := make([]scheduler.Node, len(c.Nodes))
	for i, s := range c.Nodes {
		n, err := scheduler.ParseNode(s)
		if err != nil {
			return nil, err
		}
		if seen[n.Name] {
			return nil, fmt.Errorf("execution node %s is listed more than once", n.Name)
		}
		seen[n.Name], nodes[i] = true, n
	}
	return nodes, nil
}

// fatalError 是讓行程結束的錯誤，由外部重新啟動。
type fatalError struct{ err error }

func (e *fatalError) Error() string { return e.err.Error() }
func (e *fatalError) Unwrap() error { return e.err }

// services 是 worker 角色使用的服務。
type services struct {
	pool     *pgxpool.Pool
	settings *settings.Store
	keys     *secret.Keyring
	sessions *auth.Sessions
	tokens   *auth.Tokens
	limiter  *auth.Limiter
	logger   *slog.Logger
	node     string
}

// startWorker 啟動 worker 角色的工作：登記與心跳、負責者選舉，有設定 mesh 時再加上 job 控制。ctx 取消時停止，
// 回傳的函式也會停止它們，並等待全部結束。mesh 節點停止時以 *fatalError 呼叫 fail。
func (c *ServeCmd) startWorker(ctx context.Context, fail context.CancelCauseFunc, s services) (stop func(), err error) {
	w := &worker.Worker{Conn: s.pool, Logger: s.logger, Name: s.node}
	if !c.Mesh.enabled() {
		s.logger.WarnContext(ctx, "the receptor options are not set; this worker does not run jobs, and no jobs are scheduled while it is the leader")
		ctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Go(func() { w.Run(ctx) })
		wg.Go(func() { s.runLeader(ctx, nil) })
		return func() { cancel(); wg.Wait() }, nil
	}

	nodes, err := c.Mesh.nodes()
	if err != nil {
		return nil, err
	}
	// 行程異常結束時留下的內容（含注入的憑證）由之後的 New 刪除；執行節點上的工作由 Sweeper 清除（ADR 0048）。
	dir, err := tempdir.New(c.Mesh.DataDir)
	if err != nil {
		return nil, fmt.Errorf("create receptor data directory: %w", err)
	}
	snapshots := snapshot.NewPostgres(s.pool)
	cache, err := snapshot.NewCache(snapshots, "", 0)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create project snapshot cache: %w", err), dir.Close())
	}
	// mesh 節點要在 job 停止並釋放之後才關閉，所以不隨 ctx 結束。
	mesh, err := receptor.Start(context.WithoutCancel(ctx), receptor.Config{
		NodeID: s.node, Peers: c.Mesh.Peers, CACert: c.Mesh.CACert, Cert: c.Mesh.Cert, Key: c.Mesh.Key,
		SigningKey: c.Mesh.SigningKey, DataDir: dir.Path(), Logger: s.logger,
	})
	if err != nil {
		return nil, errors.Join(err, cache.Close(), dir.Close())
	}
	go func() {
		<-mesh.Done()
		if err := mesh.Err(); err != nil {
			// 例如 mesh 上有重複的 node ID；行程還在卻不能執行 job，要讓外部發現（ADR 0021）。
			fail(&fatalError{fmt.Errorf("mesh node %s stopped: %w", s.node, err)})
		}
	}()

	creds := credential.New(s.pool, s.keys)
	projects, environments := project.New(s.pool), executionenv.New(s.pool, creds, s.settings)
	updates := projectupdate.New(projectupdate.Config{
		Projects: projects, Credentials: creds, Environments: environments, Settings: s.settings,
		Snapshots: snapshots, Cache: cache, MaxGitOperations: c.MaxGitOperations,
	})
	runs := &jobrun.Handler{
		Jobs: jobtemplate.New(s.pool, s.keys, s.settings), Projects: projects, Inventories: inventory.New(s.pool), Credentials: creds,
		Environments: environments, Settings: s.settings, Cache: cache,
	}
	commands := &jobrun.AdHoc{Handler: runs, Commands: adhoc.New(s.pool, s.keys, s.settings)}
	b := bus.New(s.pool, s.logger)
	jobs := &jobcontrol.Controller{
		Conn: s.pool, Logger: s.logger, Wake: b.Subscribe(job.ChannelWorker),
		Handlers: map[job.Type]jobcontrol.Handler{job.TypeProjectUpdate: updates, job.TypeJob: runs, job.TypeAdHocCommand: commands},
		Executor: func(node string) (executor.Executor, error) {
			return mesh.Executor(receptor.Target{Node: node, WorkType: c.Mesh.WorkType})
		},
	}
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.Name
	}
	jobs.Reachable = mesh.Watch(names)
	w.Session = jobs.Session
	sched := &scheduler.Scheduler{
		Conn: s.pool, Logger: s.logger, Wake: b.Subscribe(job.ChannelSchedule),
		Nodes: func(job.Job) []scheduler.Node { return nodes },
		Limit: func(ctx context.Context) (int64, error) { return s.settings.Int(ctx, settings.MaxConcurrentJobs) },
	}
	sweeper := &jobcontrol.Sweeper{Conn: s.pool, Logger: s.logger, Release: mesh.ReleaseAbandoned}

	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { b.Run(runCtx) })
	wg.Go(func() { w.Run(runCtx) })
	wg.Go(func() { s.runLeader(runCtx, []func(context.Context){sched.Run, sweeper.Run}) })
	return func() {
		cancel()
		wg.Wait()
		closeCtx, cancelClose := context.WithTimeout(context.WithoutCancel(ctx), meshCloseTimeout)
		defer cancelClose()
		if err := errors.Join(mesh.Close(closeCtx), cache.Close(), dir.Close()); err != nil {
			s.logger.WarnContext(ctx, "stop mesh node and remove temporary files", "error", err)
		}
	}, nil
}

// runLeader 參加負責者選舉，成為負責者時執行同一時間只需要一個副本做的工作（ADR 0042）與 extra，直到 ctx 取消。
func (s services) runLeader(ctx context.Context, extra []func(context.Context)) {
	reaper := &worker.Reaper{Conn: s.pool, Logger: s.logger, OnLost: func(ctx context.Context, tx pgx.Tx, w worker.Lost) error {
		returned, failed, err := job.Lost(ctx, tx, w.ID)
		if err == nil && len(returned)+len(failed) > 0 {
			s.logger.WarnContext(ctx, "jobs lost their worker", "worker", w.Name, "returned", returned, "failed", failed)
		}
		return err
	}}
	cleaner := &audit.Cleaner{Conn: s.pool, Logger: s.logger, Retention: func(ctx context.Context) (int64, error) {
		return s.settings.Int(ctx, settings.ActivityRetentionDays)
	}}
	snapshots := &snapshot.Cleaner{Store: snapshot.NewPostgres(s.pool), Logger: s.logger, Keep: func(ctx context.Context) (int64, error) {
		return s.settings.Int(ctx, settings.ProjectSnapshotRetention)
	}}
	jobs := &job.Cleaner{Conn: s.pool, Logger: s.logger, Retention: func(ctx context.Context) (int64, error) {
		return s.settings.Int(ctx, settings.JobRetentionDays)
	}}
	tasks := append([]func(context.Context){
		reaper.Run,
		func(ctx context.Context) { snapshots.Run(ctx, cleanupInterval) },
		func(ctx context.Context) { s.sessions.RunCleanup(ctx, cleanupInterval, s.logger) },
		func(ctx context.Context) { s.tokens.RunCleanup(ctx, cleanupInterval, s.logger) },
		func(ctx context.Context) { s.limiter.RunCleanup(ctx, cleanupInterval, s.logger) },
		func(ctx context.Context) { cleaner.Run(ctx, cleanupInterval) },
		func(ctx context.Context) { jobs.Run(ctx, cleanupInterval) },
	}, extra...)
	leader := &bus.Leader{Pool: s.pool, Logger: s.logger}
	leader.Run(ctx, func(ctx context.Context) {
		var wg sync.WaitGroup
		for _, task := range tasks {
			wg.Go(func() { task(ctx) })
		}
		wg.Wait()
	})
}
