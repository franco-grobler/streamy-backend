package comments

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GetConfig reads ./config/comments.yaml relative to the working directory,
// which is the repository root when the service runs.
func TestGetConfigReadsTheConfigFile(t *testing.T) {
	t.Setenv("STREAMY_COMMENTS_DATABASE_HOST", "comments-db.internal")
	t.Setenv("STREAMY_COMMENTS_SERVER_PORT", "9097")
	t.Chdir("../..")

	config := GetConfig()

	assert.Contains(t, config.Moderation.SuspectedPatterns, "https://")
	require.Equal(t, ":9097", config.Address())
	assert.Contains(t, config.DSN(), "host=comments-db.internal")
	assert.Contains(t, config.DSN(), "dbname=streamy_comments")
}
