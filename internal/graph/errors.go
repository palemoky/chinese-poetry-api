package graph

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/palemoky/chinese-poetry-api/internal/logger"
)

// publicError 是消息可以原样返回给调用方的错误：参数越界、ID 格式不对这类调用方能自己
// 改正的问题，以及「语义检索未启用」这类有意告知的状态。
//
// resolver 返回的其他错误一律当作内部错误：它们多半来自数据库，消息里带着表名、
// SQL 片段这类不该给调用方看的细节，由 presentError 换成一句笼统的说明并记入日志。
type publicError struct{ err error }

func (e *publicError) Error() string { return e.err.Error() }
func (e *publicError) Unwrap() error { return e.err }

// publicErrorf 构造一个 publicError，用法同 fmt.Errorf。
func publicErrorf(format string, args ...any) error {
	return &publicError{err: fmt.Errorf(format, args...)}
}

// asPublicError 把 err 标记为可以原样返回的错误，nil 原样返回。
func asPublicError(err error) error {
	if err == nil {
		return nil
	}
	return &publicError{err: err}
}

// 返回给调用方的笼统说明。
const (
	internalErrorMessage = "internal server error"
	timeoutErrorMessage  = "request timed out"
)

// errPanic 是 resolver panic 后交给 presentError 的错误，panic 本身已在 recoverPanic 里记过。
var errPanic = errors.New(internalErrorMessage)

// presentError 决定每个错误以什么面目返回给调用方。
//
// GraphQL 出错时 HTTP 状态仍是 200，访问日志里看不出异常，
// 所以内部错误必须在这里记下来，否则线上出了问题无从查起。
func presentError(ctx context.Context, err error) *gqlerror.Error {
	presented := graphql.DefaultErrorPresenter(ctx, err)

	var public *publicError
	switch {
	case presented.Err == nil, isIntrospectionPath(presented.Path):
		// gqlgen 自己产生的错误：语法、校验、复杂度超限、内省被关闭等，都是说给调用方听的
	case errors.As(err, &public), errors.Is(err, gorm.ErrRecordNotFound):
	case errors.Is(err, errPanic):
	case errors.Is(err, context.Canceled):
		// 调用方已经断开，没有人在等这个结果
		presented.Message = timeoutErrorMessage
	case errors.Is(err, context.DeadlineExceeded):
		logger.Warn("GraphQL resolver timed out",
			zap.String("path", presented.Path.String()), zap.Error(presented.Err))
		presented.Message = timeoutErrorMessage
	default:
		logger.Error("GraphQL resolver failed",
			zap.String("path", presented.Path.String()), zap.Error(presented.Err))
		presented.Message = internalErrorMessage
	}
	return presented
}

// isIntrospectionPath 判断错误是否出在内省字段（__schema、__type）上。
// 这些字段由 gqlgen 实现，不经过我们的 resolver，出的错只会是「内省已关闭」。
func isIntrospectionPath(path ast.Path) bool {
	if len(path) == 0 {
		return false
	}
	name, ok := path[0].(ast.PathName)
	return ok && strings.HasPrefix(string(name), "__")
}

// recoverPanic 把 resolver 的 panic 记进结构化日志。gqlgen 默认把调用栈直接打到 stderr，
// 与其余的 zap 日志混在一起无法按字段检索。
func recoverPanic(_ context.Context, p any) error {
	logger.Error("GraphQL resolver panicked", zap.Any("panic", p), zap.Stack("stack"))
	return errPanic
}
