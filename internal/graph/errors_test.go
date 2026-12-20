package graph

import (
	"testing"

	"github.com/99designs/gqlgen/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/palemoky/chinese-poetry-api/internal/logger"
)

// observeLogs 在测试期间把全局日志换成可检查的实例。
func observeLogs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	prev := logger.L
	logger.L = zap.New(core)
	t.Cleanup(func() { logger.L = prev })
	return logs
}

// 数据库故障时，调用方只看到一句笼统的说明，原因记在服务端日志里：
// GraphQL 出错仍回 200，访问日志看不出异常，这条日志是唯一的线索。
func TestInternalErrorsAreMaskedAndLogged(t *testing.T) {
	resolver, repo := setupTestResolver(t)
	createTestData(t, repo)
	c := client.New(NewServer(resolver, ServerOptions{ComplexityLimit: 5000}))
	logs := observeLogs(t)

	sqlDB, err := repo.DB().DB.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	var resp map[string]any
	err = c.Post(`{ poems { totalCount } }`, &resp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), internalErrorMessage)
	assert.NotContains(t, err.Error(), "sql", "database details must not reach the caller")

	entries := logs.FilterMessage("GraphQL resolver failed").AllUntimed()
	require.Len(t, entries, 1)
	assert.Equal(t, zapcore.ErrorLevel, entries[0].Level)
	assert.Equal(t, "poems", entries[0].ContextMap()["path"])
	assert.Contains(t, entries[0].ContextMap()["error"], "sql")
}

// 调用方自己能改正的错误原样返回，也不算服务端故障。
func TestCallerErrorsPassThroughUnlogged(t *testing.T) {
	resolver, repo := setupTestResolver(t)
	createTestData(t, repo)
	c := client.New(NewServer(resolver, ServerOptions{ComplexityLimit: 5000}))
	logs := observeLogs(t)

	cases := map[string]string{
		`{ poems(pageSize: 1000) { totalCount } }`:   "pageSize must be between",
		`{ poems(dynastyId: "x") { totalCount } }`:   "invalid",
		`{ author(id: "abc") { name } }`:             "invalid author id",
		`{ author(id: "987654321") { name } }`:       "record not found",
		`{ poems(pageSize: "many") { totalCount } }`: "Int cannot represent",
		`{ nope }`: "nope",
	}
	for query, want := range cases {
		var resp map[string]any
		err := c.Post(query, &resp)
		require.Error(t, err, query)
		assert.Contains(t, err.Error(), want, query)
		assert.NotContains(t, err.Error(), internalErrorMessage, query)
	}

	// 关闭内省后的报错同样是说给调用方听的
	var resp map[string]any
	err := c.Post(`{ __schema { queryType { name } } }`, &resp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "introspection disabled")

	assert.Zero(t, logs.Len(), "caller mistakes are not server errors")
}

func TestRecoverPanicIsLogged(t *testing.T) {
	logs := observeLogs(t)

	err := recoverPanic(t.Context(), "boom")
	assert.ErrorIs(t, err, errPanic)

	entries := logs.FilterMessage("GraphQL resolver panicked").AllUntimed()
	require.Len(t, entries, 1)
	assert.Equal(t, "boom", entries[0].ContextMap()["panic"])
	assert.Contains(t, presentError(t.Context(), err).Message, internalErrorMessage)
	assert.Len(t, logs.AllUntimed(), 1, "a panic is logged once, not again by the presenter")
}
