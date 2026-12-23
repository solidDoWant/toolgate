//go:build integration

package gateway_test

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/toolgate/api/v1alpha1"
	"github.com/solidDoWant/toolgate/internal/store"
)

// policyChangeBound is how soon after a grant or temporary block changes or
// expires open sessions must get list_changed.
const policyChangeBound = 5 * time.Second

var rowCounter atomic.Int64

// rowID returns a new 32-hex-character ID for a grant or block row.
func rowID() string {
	return fmt.Sprintf("%032x", rowCounter.Add(1))
}

var optInForAlice = v1alpha1.Access{Users: []string{"alice"}, Environments: "opt-in"}

// insertGrant inserts a live grant for principal on server, as the Grants
// page does: the row and grant:<id> in one transaction. It returns the ID and
// the expiry PostgreSQL recorded.
func (f *mcpFixture) insertGrant(t *testing.T, principal, server, tool, session string, lifetime time.Duration) (string, time.Time) {
	t.Helper()

	id := rowID()

	var (
		sessionID *string
		expiresAt time.Time
	)

	if session != "" {
		sessionID = &session
	}

	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), `INSERT INTO grants (id, principal, template_ns, template_name, tool, session_id, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, now() + make_interval(secs => $7)) RETURNING expires_at`,
			id, principal, templateNamespace, server, tool, sessionID, lifetime.Seconds()).Scan(&expiresAt); err != nil {
			return err
		}

		return store.Notify(t.Context(), tx, store.KindGrant, id)
	}))

	return id, expiresAt
}

// shortenGrant moves a grant's expires_at to lifetime from now and sends
// grant:<id>, as a grant created with that lifetime would, so a test need not
// wait for the shortest lifetime a page offers.
func (f *mcpFixture) shortenGrant(t *testing.T, id string, lifetime time.Duration) time.Time {
	t.Helper()

	var expiresAt time.Time

	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), `UPDATE grants SET expires_at = now() + make_interval(secs => $2) WHERE id = $1 RETURNING expires_at`,
			id, lifetime.Seconds()).Scan(&expiresAt); err != nil {
			return err
		}

		return store.Notify(t.Context(), tx, store.KindGrant, id)
	}))

	return expiresAt
}

// revokeGrant revokes a grant and sends grant:<id>.
func (f *mcpFixture) revokeGrant(t *testing.T, id string) {
	t.Helper()

	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `UPDATE grants SET revoked_at = now(), revoked_by = 'test' WHERE id = $1`, id); err != nil {
			return err
		}

		return store.Notify(t.Context(), tx, store.KindGrant, id)
	}))
}

// insertBlock inserts a temporary block. With notify, block:<id> is sent in
// the same transaction, as the Blocks page does.
func (f *mcpFixture) insertBlock(t *testing.T, match v1alpha1.RuleMatch, reason string, lifetime time.Duration, notify bool) (string, time.Time) {
	t.Helper()

	id := rowID()
	encoded, err := json.Marshal(match)
	require.NoError(t, err)

	var expiresAt time.Time

	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), `INSERT INTO temporary_blocks (id, match, reason, created_by, expires_at)
			VALUES ($1, $2, $3, 'admin', now() + make_interval(secs => $4)) RETURNING expires_at`,
			id, encoded, reason, lifetime.Seconds()).Scan(&expiresAt); err != nil {
			return err
		}

		if !notify {
			return nil
		}

		return store.Notify(t.Context(), tx, store.KindBlock, id)
	}))

	return id, expiresAt
}

func TestGrants(t *testing.T) {
	t.Parallel()

	t.Run("a grant created on another replica lets the retry of a refused enable through, and the call records the grant", func(t *testing.T) {
		fixture := newMCPFixture(t)
		fixture.addEnableTemplate("github", "per-user", optInForAlice)
		fixture.startUpstream(t, "github")
		client := fixture.connectObserved(t, alice())

		refused := awaitEnable(t, startEnable(t, client.session, "github"))
		assert.Contains(t, refused.err, `Server "github" can be used only from an attested environment`)

		// Another replica writes the grant: the replicas share only rows.
		grant, _ := fixture.insertGrant(t, "alice", "github", "", "", time.Hour)

		fixture.enableWithTools(t, client, "github", "user:alice", "echo")

		result := callTool(t, client.session, "github__echo", map[string]any{"text": "granted"})
		require.False(t, result.IsError, resultText(result))

		decisions := fixture.auditRows(t, "tool.decision")
		require.Len(t, decisions, 1)
		assert.Equal(t, "allow", decisions[0].Details["decision"])
		assert.Equal(t, grant, decisions[0].Details["grant"])
	})

	t.Run("a grant reaching expires_at refuses the next call and sends list_changed within 5 s", func(t *testing.T) {
		fixture := newMCPFixture(t)
		fixture.addEnableTemplate("github", "per-user", optInForAlice)
		fixture.startUpstream(t, "github")

		_, expiresAt := fixture.insertGrant(t, "alice", "github", "", "", 3*time.Second)

		client := fixture.connectObserved(t, alice())
		fixture.enableWithTools(t, client, "github", "user:alice", "echo")
		before := listChangedAfterEnable(t, client)
		require.True(t, time.Now().Before(expiresAt), "the grant expired before the enable's list_changed settled")

		require.Eventually(t, func() bool { return client.listChangedCount() > before }, time.Until(expiresAt)+policyChangeBound, 10*time.Millisecond,
			"no list_changed within 5 s of the grant's expiry")
		assert.Less(t, time.Since(expiresAt), policyChangeBound)
		assert.ElementsMatch(t, metaToolNames, toolNames(t, client.session))

		refused := callTool(t, client.session, "github__echo", map[string]any{"text": "x"})
		assert.True(t, refused.IsError)
		assert.Contains(t, resultText(refused), "attested environment")
		assert.Equal(t, []string{"github"}, fixture.enabledServers(t, "alice", "session-1"), "a grant's expiry stops nothing")
	})

	t.Run("a revoked grant refuses the next call and the principal's streams get list_changed within 5 s; other principals get none", func(t *testing.T) {
		fixture := newMCPFixture(t)
		fixture.addEnableTemplate("github", "per-user", optInForAlice)
		fixture.addEnableTemplate("open", "per-user", anyone)
		fixture.startUpstream(t, "github")
		fixture.startUpstream(t, "open")

		grant, _ := fixture.insertGrant(t, "alice", "github", "", "", time.Hour)

		client := fixture.connectObserved(t, alice())
		fixture.enableWithTools(t, client, "github", "user:alice", "echo")

		bobs := fixture.connectObserved(t, bob())
		fixture.enableWithTools(t, bobs, "open", "user:bob", "echo")

		// Count only what the revoke causes.
		before := listChangedAfterEnable(t, client)
		bobsBefore := listChangedAfterEnable(t, bobs)

		revoked := time.Now()

		fixture.revokeGrant(t, grant)

		refused := callTool(t, client.session, "github__echo", map[string]any{"text": "x"})
		assert.True(t, refused.IsError, "the next decision loads fresh state")

		require.Eventually(t, func() bool { return client.listChangedCount() > before }, policyChangeBound, 10*time.Millisecond)
		assert.Less(t, time.Since(revoked), policyChangeBound)
		assert.ElementsMatch(t, metaToolNames, toolNames(t, client.session))
		assert.Equal(t, bobsBefore, bobs.listChangedCount(), "bob's stream got a list_changed for alice's revoked grant")
	})

	t.Run("a grant revoked while the enable waits for its instance refuses the enable when the instance is ready", func(t *testing.T) {
		fixture := newMCPFixture(t)
		template := fixture.addEnableTemplate("github", "per-user", optInForAlice)

		grant, _ := fixture.insertGrant(t, "alice", "github", "", "", time.Hour)

		client := fixture.connectObserved(t, alice())
		results := startEnable(t, client.session, "github")
		instance := fixture.awaitInstance(t, template, "user:alice")

		fixture.revokeGrant(t, grant)
		fixture.markReady(t, instance.ID, "echo")

		assert.Contains(t, awaitEnable(t, results).err, "attested environment")
		assert.Empty(t, fixture.enabledServers(t, "alice", "session-1"), "the refused enable deletes its session_servers row")
	})

	t.Run("a grant narrowed to one session refuses an enable from another session of the same user", func(t *testing.T) {
		fixture := newMCPFixture(t)
		fixture.addEnableTemplate("github", "per-user", optInForAlice)
		fixture.insertGrant(t, "alice", "github", "", "session-1", time.Hour)

		otherSession := alice()
		otherSession.session = "session-2"
		other := fixture.connectObserved(t, otherSession)
		assert.Contains(t, awaitEnable(t, startEnable(t, other.session, "github")).err, "attested environment")

		narrowed := fixture.connectObserved(t, alice())
		fixture.enableWithTools(t, narrowed, "github", "user:alice", "echo")
	})
}

func TestTemporaryBlocks(t *testing.T) {
	t.Parallel()

	t.Run("a temporary block made on one replica sends list_changed on every replica within 5 s and refuses calls with its reason", func(t *testing.T) {
		fixture := newMCPFixture(t)
		fixture.addEnableTemplate("github", "per-user", anyone)
		fixture.startUpstream(t, "github")

		first := fixture.connectObserved(t, alice())
		fixture.enableWithTools(t, first, "github", "user:alice", "echo")

		other := fixture.replica(t)
		second := fixture.connectObservedTo(t, other.URL, bob())
		results := startEnable(t, second.session, "github")
		bobInstance := fixture.awaitInstance(t, fixture.catalogTemplate(t, "github"), "user:bob")
		fixture.markReady(t, bobInstance.ID, "echo")
		require.Empty(t, awaitEnable(t, results).err)

		// Count only what the block causes.
		firstBefore := listChangedAfterEnable(t, first)
		secondBefore := listChangedAfterEnable(t, second)

		created := time.Now()
		block, expiresAt := fixture.insertBlock(t, v1alpha1.RuleMatch{Servers: []string{"github"}}, "Incident 7.", time.Hour, true)

		// Exactly one list_changed per session: the block changes both the
		// proxied tools and the discovery meta tools' descriptions in one sync.
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			assert.Equal(collect, firstBefore+1, first.listChangedCount(), "list_changed on the replica the block was made on")
			assert.Equal(collect, secondBefore+1, second.listChangedCount(), "list_changed on the other replica")
		}, policyChangeBound, 10*time.Millisecond, "not every replica sent exactly one list_changed within 5 s")
		assert.Less(t, time.Since(created), policyChangeBound)
		assert.ElementsMatch(t, metaToolNames, toolNames(t, first.session))
		assert.ElementsMatch(t, metaToolNames, toolNames(t, second.session))

		refused := callTool(t, first.session, "github__echo", map[string]any{"text": "x"})
		assert.True(t, refused.IsError)
		assert.Equal(t, fmt.Sprintf("Blocked by an admin until %s: Incident 7. (block %s).", expiresAt.UTC().Format(time.RFC3339), block), resultText(refused))

		decisions := fixture.auditRows(t, "tool.decision")
		require.Len(t, decisions, 1)
		assert.Equal(t, block, decisions[0].Details["block"])
		assert.Equal(t, "temporary-block", decisions[0].Details["step"])
	})

	t.Run("a temporary block reaching expires_at sends list_changed and the tools come back without a new enable", func(t *testing.T) {
		fixture := newMCPFixture(t)
		fixture.addEnableTemplate("github", "per-user", anyone)
		fixture.startUpstream(t, "github")

		client := fixture.connectObserved(t, alice())
		fixture.enableWithTools(t, client, "github", "user:alice", "echo")
		before := listChangedAfterEnable(t, client)

		_, expiresAt := fixture.insertBlock(t, v1alpha1.RuleMatch{Tools: []string{"github__echo"}}, "Short freeze.", 3*time.Second, true)
		before = awaitListChanged(t, client, before, policyChangeBound)
		assert.ElementsMatch(t, metaToolNames, toolNames(t, client.session))

		require.Eventually(t, func() bool { return client.listChangedCount() > before }, time.Until(expiresAt)+policyChangeBound, 10*time.Millisecond,
			"no list_changed within 5 s of the block's expiry")
		assert.Less(t, time.Since(expiresAt), policyChangeBound)
		assert.ElementsMatch(t, append(metaToolNames, "github__echo"), toolNames(t, client.session))

		result := callTool(t, client.session, "github__echo", map[string]any{"text": "back"})
		require.False(t, result.IsError, resultText(result))
	})

	t.Run("after a LISTEN reconnect every stream gets list_changed and the expiry timer is reset", func(t *testing.T) {
		fixture := newMCPFixture(t)
		fixture.addEnableTemplate("github", "per-user", anyone)
		fixture.startUpstream(t, "github")

		client := fixture.connectObserved(t, alice())
		fixture.enableWithTools(t, client, "github", "user:alice", "echo")
		before := listChangedAfterEnable(t, client)

		// The block's notification is lost: only the reconnect tells the
		// replica about it.
		_, expiresAt := fixture.insertBlock(t, v1alpha1.RuleMatch{Servers: []string{"github"}}, "Lost notification.", 4*time.Second, false)

		var terminated int
		require.NoError(t, fixture.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND query LIKE 'LISTEN%' AND pid <> pg_backend_pid()) AS t").Scan(&terminated))
		require.Positive(t, terminated)

		before = awaitListChanged(t, client, before, policyChangeBound,
			"no list_changed after the LISTEN reconnect")
		assert.ElementsMatch(t, metaToolNames, toolNames(t, client.session))

		require.Eventually(t, func() bool { return client.listChangedCount() > before }, time.Until(expiresAt)+policyChangeBound, 10*time.Millisecond,
			"the expiry timer wasn't reset after the reconnect")
		assert.ElementsMatch(t, append(metaToolNames, "github__echo"), toolNames(t, client.session))
	})
}

// listChangedAfterEnable waits for the list_changed of an enable that
// returned, then returns the client's count once it holds still. An enable
// can send a second list_changed a moment after the first: the enable's own
// sync and the sync for its instance's notification run at the same time,
// and each can change the list. Counting from the settled value counts only
// what the next change causes.
func listChangedAfterEnable(t *testing.T, client *observedClient) int {
	t.Helper()

	require.Eventually(t, func() bool { return client.listChangedCount() >= 1 }, waitTimeout, 10*time.Millisecond, "no list_changed after the enable")

	return settledListChangedCount(t, client)
}

// awaitListChanged waits up to bound for a list_changed after the first before
// ones, then returns the client's count once it holds still. One change can
// send more than one list_changed: the go-sdk joins only those that are
// milliseconds apart, and on a busy machine one sync can take longer. So a
// test must not wait for an exact count, which can be passed between two polls.
func awaitListChanged(t *testing.T, client *observedClient, before int, bound time.Duration, message ...any) int {
	t.Helper()

	require.Eventually(t, func() bool { return client.listChangedCount() > before }, bound, 10*time.Millisecond, message...)

	return settledListChangedCount(t, client)
}

// settledListChangedCount returns the client's list_changed count once it
// has not changed for a quiet period, so a notification still in flight from
// earlier steps is not counted as caused by the next one.
func settledListChangedCount(t *testing.T, client *observedClient) int {
	t.Helper()

	const quiet = 300 * time.Millisecond

	count := client.listChangedCount()
	stableSince := time.Now()
	deadline := time.Now().Add(waitTimeout)

	for time.Since(stableSince) < quiet {
		require.True(t, time.Now().Before(deadline), "list_changed count never settled")
		time.Sleep(10 * time.Millisecond)

		if current := client.listChangedCount(); current != count {
			count, stableSince = current, time.Now()
		}
	}

	return count
}
