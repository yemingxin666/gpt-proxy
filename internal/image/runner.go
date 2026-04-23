package image

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/432539/gpt2api/internal/scheduler"
	"github.com/432539/gpt2api/internal/upstream/openaiimages"
	"github.com/432539/gpt2api/pkg/logger"
)

// Runner 单次/多次生图的执行器。封装账号调度 + OpenAI 兼容图片中转调用。
type RunnerConfig struct {
	BaseURL        string
	RequestTimeout time.Duration
}

type Runner struct {
	sched *scheduler.Scheduler
	dao   *DAO
	cfg   RunnerConfig
}

// NewRunner 构造 Runner。
func NewRunner(sched *scheduler.Scheduler, dao *DAO, cfg RunnerConfig) *Runner {
	return &Runner{sched: sched, dao: dao, cfg: cfg}
}

// ReferenceImage 是图生图/编辑的一张参考图输入。
// 只需要提供原始字节 + 可选的文件名。
type ReferenceImage = openaiimages.ReferenceImage

// RunOptions 是单次生图的输入。
type RunOptions struct {
	TaskID            string
	UserID            uint64
	KeyID             uint64
	ModelID           uint64
	UpstreamModel     string
	Prompt            string
	N                 int
	Size              string
	MaxAttempts       int
	PerAttemptTimeout time.Duration
	PollMaxWait       time.Duration
	References        []ReferenceImage
}

// RunResult 是单次生图的输出。
type RunResult struct {
	Status         string // success / failed
	ConversationID string
	AccountID      uint64
	FileIDs        []string
	SignedURLs     []string
	ContentTypes   []string
	ErrorCode      string
	ErrorMessage   string
	Attempts       int // 跨账号尝试次数(runOnce 次数)
	DurationMs     int64
}

// Run 执行生图。会同步阻塞直到完成/失败;调用方自行做超时控制(传 ctx)。
func (r *Runner) Run(ctx context.Context, opt RunOptions) *RunResult {
	start := time.Now()
	if opt.MaxAttempts <= 0 {
		// 默认只跑 1 次,不为"没命中"做跨账号重试。
		// 仅当首轮因为没调度到账号 / 账号被硬限流时,才会用 MaxAttempts>1 做 1 次换账号重试。
		opt.MaxAttempts = 1
	}
	if opt.PerAttemptTimeout <= 0 {
		opt.PerAttemptTimeout = 6 * time.Minute
	}
	if opt.PollMaxWait <= 0 {
		opt.PollMaxWait = 300 * time.Second
	}
	if opt.UpstreamModel == "" {
		opt.UpstreamModel = "gpt-image-2"
	}
	if opt.N <= 0 {
		opt.N = 1
	}

	result := &RunResult{Status: StatusFailed, ErrorCode: ErrUnknown}

	// 仅当有 DAO 和 taskID 时才落库
	if r.dao != nil && opt.TaskID != "" {
		_ = r.dao.MarkRunning(ctx, opt.TaskID, 0)
	}

	for attempt := 1; attempt <= opt.MaxAttempts; attempt++ {
		result.Attempts = attempt
		if err := ctx.Err(); err != nil {
			result.ErrorCode = ErrUnknown
			result.ErrorMessage = err.Error()
			break
		}

		attemptCtx, cancel := context.WithTimeout(ctx, opt.PerAttemptTimeout)
		ok, status, err := r.runOnce(attemptCtx, opt, result)
		cancel()

		if ok {
			result.Status = StatusSuccess
			result.ErrorCode = ""
			result.ErrorMessage = ""
			break
		}
		if err != nil {
			result.ErrorMessage = err.Error()
		}
		result.ErrorCode = status

		// 仅对"账号级硬错误"做一次跨账号重试:限流 / 无账号 / 鉴权失败。
		// 其他错误(poll 超时 / 上游 5xx / 网络错)直接抛给用户,不再悄悄吞掉时间。
		if attempt >= opt.MaxAttempts {
			break
		}
		if status != ErrRateLimited && status != ErrNoAccount && status != ErrAuthRequired {
			break
		}
		logger.L().Info("image runner retry with another account",
			zap.String("task_id", opt.TaskID),
			zap.String("reason", status),
			zap.Int("attempt", attempt))
	}

	result.DurationMs = time.Since(start).Milliseconds()

	// 落库
	if r.dao != nil && opt.TaskID != "" {
		if result.Status == StatusSuccess {
			_ = r.dao.MarkSuccess(ctx, opt.TaskID, result.ConversationID,
				result.FileIDs, result.SignedURLs, 0 /* credit_cost 由网关负责写 */)
		} else {
			_ = r.dao.MarkFailed(ctx, opt.TaskID, result.ErrorCode)
		}
	}
	return result
}

// runOnce 一次完整的尝试。返回 (ok, errorCode, err)。
// result 会被就地更新(ConversationID / FileIDs / SignedURLs / AccountID 等)。
func (r *Runner) runOnce(ctx context.Context, opt RunOptions, result *RunResult) (bool, string, error) {
	lease, err := r.sched.Dispatch(ctx, "image")
	if err != nil {
		if errors.Is(err, scheduler.ErrNoAvailable) {
			return false, ErrNoAccount, err
		}
		return false, ErrUnknown, err
	}
	defer func() {
		_ = lease.Release(context.Background())
	}()
	result.AccountID = lease.Account.ID
	// 立刻把 account_id 写回 image_tasks,供后续图片代理端点按 task_id 解出 AT。
	// MarkRunning 在 status=running 时 WHERE 不命中,所以用专门的 SetAccount。
	if r.dao != nil && opt.TaskID != "" {
		_ = r.dao.SetAccount(ctx, opt.TaskID, lease.Account.ID)
	}

	timeout := r.cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	cli := openaiimages.New(openaiimages.Options{
		BaseURL:  r.cfg.BaseURL,
		APIKey:   lease.AuthToken,
		ProxyURL: lease.ProxyURL,
		Timeout:  timeout,
	})

	model := opt.UpstreamModel
	if model == "" {
		model = "gpt-image-2"
	}
	size := opt.Size
	if size == "" {
		size = "1024x1024"
	}
	n := opt.N
	if n <= 0 {
		n = 1
	}

	var upstream *openaiimages.ImageResponse
	if len(opt.References) == 0 {
		upstream, err = cli.Generate(ctx, model, opt.Prompt, n, size)
	} else {
		upstream, err = cli.Edit(ctx, model, opt.Prompt, n, size, opt.References)
	}
	if err != nil {
		code := r.classifyUpstream(err)
		if code == ErrRateLimited {
			r.sched.MarkRateLimited(context.Background(), lease.Account.ID)
		}
		logger.L().Warn("image runner relay error",
			zap.String("task_id", opt.TaskID),
			zap.Uint64("account_id", lease.Account.ID),
			zap.Error(err))
		return false, code, err
	}
	if upstream == nil || len(upstream.URLs) == 0 {
		return false, ErrInvalidResponse, errors.New("relay returned no images")
	}

	result.ConversationID = upstream.RequestID
	result.FileIDs = nil
	result.SignedURLs = upstream.URLs
	result.ContentTypes = make([]string, len(upstream.URLs))
	for i := range result.ContentTypes {
		result.ContentTypes[i] = "image/png"
	}

	logger.L().Info("image runner relay success",
		zap.String("task_id", opt.TaskID),
		zap.Uint64("account_id", lease.Account.ID),
		zap.String("request_id", upstream.RequestID),
		zap.Int("signed_count", len(upstream.URLs)),
	)
	return true, "", nil
}

// classifyUpstream 把上游错误转成内部 error code。
func (r *Runner) classifyUpstream(err error) string {
	if err == nil {
		return ""
	}
	var ue *openaiimages.UpstreamError
	if errors.As(err, &ue) {
		if ue.IsRateLimited() {
			return ErrRateLimited
		}
		if ue.IsUnauthorized() {
			return ErrAuthRequired
		}
		return ErrUpstream
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return ErrPollTimeout
	}
	return ErrUpstream
}

// GenerateTaskID 生成对外 task_id。
func GenerateTaskID() string {
	return "img_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
}
