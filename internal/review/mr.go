package review

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// MR review (v1.11) talks to the code host through an optional backend. The
// core review package names no code host and no CLI: the backend is
// registered by a feature module (cmd/loomd/wire.go) and may be absent or
// switched off, in which case every MR route answers 404.

// MRRef names one MR: repository path ("group/name") and number.
type MRRef struct {
	Host   string `json:"host,omitempty"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url"`
}

// Target is the MR number and repository as CLI arguments.
func (r MRRef) Target() []string { return []string{strconv.Itoa(r.Number), "-R", r.Repo} }

// MRInfo is what the review needs from an MR.
type MRInfo struct {
	Title        string `json:"title"`
	SourceBranch string `json:"sourceBranch"`
	TargetBranch string `json:"targetBranch"`
	HeadCommit   string `json:"headCommit"`
	BaseCommit   string `json:"baseCommit"` // target branch commit, when reported
}

// Inline is the position of an inline comment; zero Path means a general one.
type Inline struct {
	Path      string `json:"path,omitempty"`
	Side      string `json:"side,omitempty"`
	StartLine int    `json:"startLine,omitempty"`
	EndLine   int    `json:"endLine,omitempty"`
}

// Position pins an inline comment to the MR versions it was checked
// against: OldCommit is the merge base the MR diff starts from, NewCommit
// the head. Line numbers then stay on those versions even if the MR moves.
type Position struct {
	Inline
	OldCommit string
	NewCommit string
}

// MRListing is the review state of an MR for one account.
type MRListing struct {
	Drafts []MRDraft
	Posted []MRPosted
}

// MRDraft is one of the account's draft comments.
type MRDraft struct{ ID, Body string }

// MRPosted is a published inline comment.
type MRPosted struct {
	Body string
	Inline
}

// Check validates a non-empty position.
func (in Inline) Check() error {
	if in.Path == "" {
		return nil
	}
	if err := checkRelPath(in.Path); err != nil {
		return err
	}
	if in.Side != SideOld && in.Side != SideNew {
		return invalid("side 只能是 old 或 new")
	}
	if in.StartLine < 1 || in.EndLine < in.StartLine {
		return invalid("行号不合法")
	}
	return nil
}

// MRReadKind names a read-only MR operation. It exists so a backend with a
// read cache can serve all of them from one place and still bypass the cache
// when the caller needs the current remote state.
type MRReadKind string

const (
	MRReadGet        MRReadKind = "get"
	MRReadFiles      MRReadKind = "files"
	MRReadComments   MRReadKind = "comments"
	MRReadFileReview MRReadKind = "file-review"
)

// MRReadResult is one read: the host's JSON and, for MRReadGet, the parsed
// information the review service needs.
type MRReadResult struct {
	Raw      json.RawMessage
	Info     MRInfo
	Identity string
}

// MRReadCache is implemented by a backend that caches read-only MR calls.
// refresh=true must bypass the cache: a write guard (publish, comment,
// resolve, rerun) and an explicit user refresh both need the current head and
// permissions, never a snapshot the user may have seen earlier.
type MRReadCache interface {
	ReadMR(ctx context.Context, r MRRef, kind MRReadKind, refresh bool) (MRReadResult, error)
}

// MRIdentity is implemented by a backend that can report the current account
// scope without caching it. Clients compare it before keeping previous rows.
type MRIdentity interface {
	Identity(ctx context.Context) (string, error)
}

// readMR performs one MR read through the optional cache. Backends without a
// cache keep working through the plain interface methods.
func readMR(ctx context.Context, b MRBackend, r MRRef, kind MRReadKind, refresh bool) (MRReadResult, error) {
	if c, ok := b.(MRReadCache); ok {
		return c.ReadMR(ctx, r, kind, refresh)
	}
	var res MRReadResult
	var err error
	switch kind {
	case MRReadGet:
		res.Raw, res.Info, err = b.Get(ctx, r)
	case MRReadFiles:
		res.Raw, err = b.Files(ctx, r)
	case MRReadComments:
		res.Raw, err = b.Comments(ctx, r)
	case MRReadFileReview:
		res.Raw, err = b.FileReview(ctx, r)
	default:
		return MRReadResult{}, Invalid("未知的 MR 读取类型 %q", kind)
	}
	if err == nil {
		if id, ok := b.(MRIdentity); ok {
			res.Identity, _ = id.Identity(ctx)
		}
	}
	return res, err
}

// MRBackend is the code host behind MR review. Every method returns the
// host's JSON as is; errors wrap ErrInvalid (400), ErrBackendUnavailable
// (503) or ErrBackendFailed (502) so the routes can map them.
type MRBackend interface {
	// Enabled is false while the module's switch is off: MR routes 404.
	Enabled() bool
	ParseMR(s string) (MRRef, error)
	Get(ctx context.Context, r MRRef) (json.RawMessage, MRInfo, error)
	Files(ctx context.Context, r MRRef) (json.RawMessage, error)
	Comments(ctx context.Context, r MRRef) (json.RawMessage, error)
	// Draft creates an MR draft comment pinned to pos and returns its id.
	Draft(ctx context.Context, r MRRef, body string, pos Position) (string, error)
	// List reads, fresh, the account's draft comments on the MR (Publish
	// makes every one of them public) and the posted inline comments.
	List(ctx context.Context, r MRRef) (MRListing, error)
	// SentBody is the text the host stores for a comment sent as body.
	SentBody(body string) string
	// DeleteDraft and Publish fail unless the host confirms the write.
	DeleteDraft(ctx context.Context, r MRRef, id string) error
	Publish(ctx context.Context, r MRRef, body string) error
	Reply(ctx context.Context, r MRRef, thread, body string) (json.RawMessage, error)
	// Resolve resolves (or with resolve=false reopens) an MR thread.
	Resolve(ctx context.Context, r MRRef, thread string, resolve bool) (json.RawMessage, error)
	FileReview(ctx context.Context, r MRRef) (json.RawMessage, error)
	SetFileReview(ctx context.Context, r MRRef, files []string, viewed bool) (json.RawMessage, error)
}

var (
	// ErrNoMR is MR review without an enabled backend.
	ErrNoMR = errors.New("MR 审阅未启用")
	// ErrBackendUnavailable is a backend whose tool is not installed.
	ErrBackendUnavailable = errors.New("MR 后端不可用")
	// ErrBackendFailed is a failed backend call, shown to the user as is.
	ErrBackendFailed = errors.New("MR 后端调用失败")
	// ErrInvalid marks a client mistake (400).
	ErrInvalid = errInvalid
	// ErrIdentityChanged means the code-host account could not be confirmed
	// before or after a read. The client must clear any previous account's
	// result and retry; a cached value must not be shown. The more specific
	// ErrNotLoggedIn and IdentityUnconfirmed match it too.
	ErrIdentityChanged = errors.New("代码托管工具账号已切换，请重试")
	// ErrNotLoggedIn is an account that can not be read because the code-host CLI has no login.
	ErrNotLoggedIn error = identityLost{"代码托管工具未登录，请先在终端完成登录"}
)

// identityLost is an identity failure with its own wording that still counts
// as ErrIdentityChanged, so every caller clears and retries the same way.
type identityLost struct{ msg string }

func (e identityLost) Error() string      { return e.msg }
func (identityLost) Is(target error) bool { return target == ErrIdentityChanged }

// IdentityUnconfirmed is a failed auth status read that is not a missing login.
func IdentityUnconfirmed(cause error) error {
	return identityLost{"无法确认代码托管工具账号身份：" + cause.Error()}
}

// Invalid is a client mistake with a Chinese message.
func Invalid(format string, args ...any) error { return invalid(format, args...) }

// CheckRelPath accepts a clean repo-relative path.
func CheckRelPath(p string) error { return checkRelPath(p) }

// CheckBody accepts a non-empty comment of at most 64 KiB.
func CheckBody(body string) error {
	if strings.TrimSpace(body) == "" || len(body) > maxBody {
		return invalid("评论内容不能为空，且不超过 64 KiB")
	}
	return nil
}

// mr returns the enabled backend or ErrNoMR.
func (s *Service) mr() (MRBackend, error) {
	if s.MR == nil || !s.MR.Enabled() {
		return nil, ErrNoMR
	}
	return s.MR, nil
}

// parseMR parses an MR reference with the enabled backend.
func (s *Service) parseMR(v string) (MRBackend, MRRef, error) {
	b, err := s.mr()
	if err != nil {
		return nil, MRRef{}, err
	}
	ref, err := b.ParseMR(v)
	return b, ref, err
}

// remotePath turns a git remote URL into "host/group/repo".
func remotePath(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
		if at := strings.LastIndex(strings.SplitN(s, "/", 2)[0], "@"); at >= 0 {
			s = s[at+1:]
		}
		host, rest, _ := strings.Cut(s, "/")
		if h, _, ok := strings.Cut(host, ":"); ok {
			host = h // drop a port
		}
		return strings.ToLower(host) + "/" + rest
	}
	// scp form: user@host:group/repo
	if at := strings.Index(s, "@"); at >= 0 {
		s = s[at+1:]
	}
	host, rest, ok := strings.Cut(s, ":")
	if !ok {
		return ""
	}
	return strings.ToLower(host) + "/" + strings.TrimPrefix(rest, "/")
}

// RemoteRepo is the "group/repo" path and host of a git remote URL ("" when
// it is not a host remote).
func RemoteRepo(raw string) (host, repo string) {
	p := remotePath(raw)
	host, repo, ok := strings.Cut(p, "/")
	if !ok || host == "" || repo == "" {
		return "", ""
	}
	return host, repo
}

// matchesMR reports whether a remote URL is the MR's repository. The host
// is not compared: repositories are often cloned through another git host
// name.
func matchesMR(remoteURL string, r MRRef) bool {
	p := remotePath(remoteURL)
	_, rest, ok := strings.Cut(p, "/")
	return ok && strings.EqualFold(rest, r.Repo)
}
