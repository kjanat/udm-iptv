import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test, { mock } from 'node:test';

import run, {
	bodyFor,
	commitFindings,
	groupsFromPatch,
	keyFor,
	proseBody,
	proseFindings,
	readPullRequestFiles,
	wordingMatches,
} from './comment-cop.mjs';

/** @typedef {Parameters<Parameters<typeof run>[0]['github']['rest']['pulls']['createReview']>[0]} ReviewParams */

test('flags a long implementation comment', () => {
	const groups = groupsFromPatch(
		'rule.go',
		`\
@@ -0,0 +1,4 @@
+\t// Parse the value here.
+\t// Keep the original around.
+\t// Return both values.
+\tparse(value)
`,
	);

	assert.deepEqual(groups.map(group => group.reasons), [['3 lines', 'stock technical wording']]);
});

test('does not measure Go doc comments by length', () => {
	const groups = groupsFromPatch(
		'rule.go',
		`\
@@ -0,0 +1,4 @@
+// Parser reads workflows.
+// It reports invalid syntax.
+// It returns every diagnostic.
+type Parser struct{}
`,
	);

	assert.deepEqual(groups, []);
});

test('does not measure Go field documentation by length', () => {
	const patch = [
		'@@ -1,2 +1,5 @@',
		' type Metadata struct {',
		'+\t// Defaults holds input values.',
		'+\t// Each value includes its position.',
		'+\t// Values remain in source order.',
		'+\tDefaults []*Value',
		' }',
	].join('\n');

	assert.deepEqual(groupsFromPatch('metadata.go', patch).map(group => group.reasons), [['stock technical wording']]);
});

test('recognizes a Go doc comment when its declaration follows unchanged lines', () => {
	const source = [
		'// Check scans expressions.',
		'// It preserves source positions.',
		'// It reports unavailable contexts.',
		'// Invalid expressions end the scan.',
		'func Check() {}',
	].join('\n');
	const patch = [
		'@@ -1,3 +1,5 @@',
		'-// Check scans source.',
		'+// Check scans expressions.',
		'+// It preserves source positions.',
		'+// It reports unavailable contexts.',
		' // Invalid expressions end the scan.',
		' func Check() {}',
	].join('\n');

	assert.deepEqual(groupsFromPatch('rule.go', patch, source), []);
});

test('uses the unchanged first line to recognize partial field documentation', () => {
	const source = [
		'type Metadata struct {',
		'\t// Defaults holds input values.',
		'\t// Each value includes its position.',
		'\t// Values remain in source order.',
		'\t// The checker reads these values.',
		'\tDefaults []*Value',
		'}',
	].join('\n');
	const patch = [
		'@@ -2,2 +2,5 @@',
		' \t// Defaults holds input values.',
		'+\t// Each value includes its position.',
		'+\t// Values remain in source order.',
		'+\t// The checker reads these values.',
		' \tDefaults []*Value',
	].join('\n');

	assert.deepEqual(groupsFromPatch('metadata.go', patch, source).map(group => group.reasons), [[
		'stock technical wording',
	]]);
});

test('scans a Go comment whose lines lie past the end of the source', () => {
	const patch =
		'@@ -2,0 +10,4 @@\n+\t// Parse the value here.\n+\t// Keep the original around.\n+\t// Return both values.\n+\tparse(value)';

	assert.deepEqual(groupsFromPatch('rule.go', patch, 'package rule\n').map(group => group.reasons), [[
		'3 lines',
		'stock technical wording',
	]]);
});

test('flags style tells at any length', () => {
	const groups = groupsFromPatch(
		'rule.go',
		`\
@@ -0,0 +1,2 @@
+\t// Use the cache rather than parsing twice.
+\treturn cache
`,
	);

	assert.deepEqual(groups.map(group => group.reasons), [['"X rather than Y"']]);
});

test('flags hedging in comments and Markdown', () => {
	const comment = groupsFromPatch(
		'rule.go',
		`\
@@ -0,0 +1,2 @@
+\t// The lease may not be present yet.
+\treturn lease
`,
	);
	const prose = groupsFromPatch(
		'docs/status.md',
		`\
@@ -0,0 +1,1 @@
+Playback remains unknown until a receiver reports.
`,
	);

	assert.deepEqual(comment.map(group => group.reasons), [['hedge']]);
	assert.deepEqual(prose.map(group => group.reasons), [['hedge', 'stock technical wording']]);
});

test('flags participial post-modifiers and reduced relative clauses', () => {
	for (
		const text of [
			'The marker the daemon writes is owned state.',
			'A page lists its import map and the origin serving it.',
			'Keep a build of the commit deployed by the workflow.',
			'Count the pages that version ships.',
			'Count the pages this version ships.',
		]
	) {
		const reasons = ['participial post-modifier'];
		if (text.startsWith('Keep ')) reasons.push('stock technical wording');
		assert.deepEqual(proseFindings('commit 1234567', text).map(finding => finding.reasons), [reasons], text);
	}
	for (
		const text of [
			'The marker that the daemon writes is owned state.',
			'A page lists its import map and its origin.',
			'The following page lists the remaining addresses.',
			'The test failed.',
			'The daemon is running on the uplink.',
			'A finding posts a review that requests changes.',
		]
	) {
		const want = text.includes('remaining') ? [['stock technical wording']] : [];
		assert.deepEqual(proseFindings('commit 1234567', text).map(finding => finding.reasons), want, text);
	}
});

test('flags comparisons without a marker phrase and narrated history', () => {
	for (
		const [text, reason] of [
			['The importer maps it to none and no longer collapses it into the weaker setting.', '"X, no longer Y"'],
			['Ownership comes from dpkg-query alone.', '"X, no longer Y"'],
			['Nothing lets it read a default in place of an answer.', '"X, no longer Y"'],
			['The lock is held through cleanup and not released early.', '"X, no longer Y"'],
			['Before, the failure surfaced later as a connection error.', 'narrated history'],
			['It reads the record. Previously, the hook patched the event.', 'narrated history'],
			['That value used to come from the hook.', 'narrated history'],
		]
	) {
		const reasons = [reason];
		if (text.includes('record')) reasons.push('stock technical wording');
		assert.deepEqual(proseFindings('commit 1234567', text).map(finding => finding.reasons), [reasons], text);
	}
	for (
		const text of [
			'The hook sets the address before it installs the routes.',
			'Run the check before the change.',
		]
	) {
		assert.deepEqual(proseFindings('commit 1234567', text), [], text);
	}
});

test('sees a tell that a wrapped line splits', () => {
	const message =
		'fix: restart on a lost lease\n\nA lost lease restarts the service instead\nof leaving an active unit with no address.';
	assert.deepEqual(commitFindings('commit 1234567', message).map(finding => finding.reasons), [['"X instead of Y"']]);
	assert.deepEqual(
		proseFindings('pull request description', 'Reads the record\nrather than the file.').map(f => f.reasons),
		[[
			'"X rather than Y"',
			'stock technical wording',
		]],
	);
});

test('flags a commit subject over fifty characters', () => {
	const long = `ci: ${'x'.repeat(47)}\n\nBody.`;
	assert.deepEqual(commitFindings('commit 1234567', long).map(finding => finding.reasons), [[
		'subject longer than 50 characters',
	]]);
	assert.deepEqual(commitFindings('commit 1234567', `ci: ${'x'.repeat(46)}\n\nBody.`), []);
	const both = `${'x'.repeat(51)}\n\nKeep the origin serving it.`;
	assert.deepEqual(commitFindings('commit 1234567', both).map(finding => finding.reasons), [[
		'subject longer than 50 characters',
		'participial post-modifier',
		'stock technical wording',
	]]);
});

test('flags tells inside Go string literals', () => {
	const groups = groupsFromPatch(
		'status.go',
		`\
@@ -0,0 +1,3 @@
+\tmatched := "VLAN configuration matches (DHCP and playback not verified)"
+\tname := fmt.Sprintf("%s on %s", link, parent)
+\treturn matched + name
`,
	);

	assert.deepEqual(groups.map(group => [group.start, group.reasons]), [[1, ['verification disclaimer', 'hedge']]]);
});

test('ignores Go struct tags and strings without tells', () => {
	const groups = groupsFromPatch(
		'status.go',
		`\
@@ -0,0 +1,3 @@
+type vlanCheck struct {
+\tStatus string \`json:"status,omitempty"\`
+}
`,
	);

	assert.deepEqual(groups, []);
});

test('ignores string literals in Go test files', () => {
	const workarounds = new Map([
		['internal/config/config_test.go', [
			'\t\t{"unquoted words keep inner whitespace", "IPTV_X=a  b \\t\\n", map[string]string{"IPTV_X": "a  b"}},',
			'\t\t{"hash and semicolon comment lines", "# c\\n  ; c\\n;IPTV_X=1\\n\\t#IPTV_Y=2\\nIPTV_Z=3\\n", map[string]string{"IPTV_Z": "3"}},',
		]],
		['internal/proxyinventory/inspect_timeout_budget_test.go', [
			'\twriteExecutableFakeScript(t, filepath.Join(pathDirectory, "dpkg-query"), "case \\"$*\\" in\\n"+',
			'\t\t"\'-S "+commands.discoveredImproxyPath+"\') printf \'improxy: %s\\\\n\' \\"$2\\" ;;\\n"+',
			"\t\t\"'-W -f=${Version} improxy') printf '%s' '\"+fakeImproxyPackageVersion+\"' ;;\\n\"+",
			'\t\t"*) printf \'dpkg-query: no path found matching pattern %s\\\\n\' \\"$*\\" >&2\\n   exit 1 ;;\\n"+',
			'\t\t"esac\\n")',
		]],
		['internal/installer/package_migration_test.go', [
			'\thandover := filepath.Join(state, "legacy-network.pending")',
			'\t\tassertPackageScriptSyncedTheFileBeforeTheRename(t, synced[0], "legacy-network.", handover)',
		]],
		['internal/service/daemon_test.go', [
			'\t\t\tt.Fatalf("the netlink %s reader outlived the reconciler of a released record", name)',
		]],
		['internal/network/lease_test.go', [
			'\t\tt.Fatalf("start after the kernel removed a recorded route: %v", err)',
			'\t\tt.Fatalf("failed delete of a recorded route: %v", err)',
		]],
	]);
	const flaggedLines = Object.fromEntries(
		[...workarounds].map(([path, lines]) => {
			const patch = `@@ -0,0 +1,${lines.length} @@\n${lines.map(line => `+${line}`).join('\n')}\n`;
			return [path, groupsFromPatch(path, patch).map(group => group.start)];
		}),
	);

	assert.deepEqual(flaggedLines, {
		'internal/config/config_test.go': [],
		'internal/proxyinventory/inspect_timeout_budget_test.go': [],
		'internal/installer/package_migration_test.go': [],
		'internal/service/daemon_test.go': [],
		'internal/network/lease_test.go': [],
	});
});

test('scans comments in Go test files', () => {
	const groups = groupsFromPatch('internal/network/lease_test.go', '@@ -0,0 +1,1 @@\n+\t// Keep the recorded route.\n');

	assert.deepEqual(groups.map(group => group.reasons), [['stock technical wording']]);
});

test('ignores Go strings without two words', () => {
	const groups = groupsFromPatch(
		'internal/installer/legacy_network.go',
		`\
@@ -0,0 +1,4 @@
+\tv4EnvironmentFileCommentStart = "#;"
+\tlegacyNetworkPending = "legacy-network.pending"
+\treturn strings.Join(parts, "; ")
+\tcommand.MarkFlagsMutuallyExclusive("keep-config", "keep-data", "purge")
`,
	);

	assert.deepEqual(groups, []);
});

test('ignores Go format strings with only fmt verbs and punctuation', () => {
	const groups = groupsFromPatch(
		'internal/config/v4_environment_file.go',
		`\
@@ -0,0 +1,5 @@
+\tv4EnvironmentFileCommentStart = "#\\x3b"
+\treturn fmt.Sprintf("%v; %v", systemErr, offlineErr)
+\treturn fmt.Sprintf("%s;%-8s; %[2]q", key, value)
+\treturn fmt.Sprintf("%d%%; %.2f", count, ratio)
+\treturn fmt.Sprintf("%s=%q; %s", key, value, rest)
`,
	);

	assert.deepEqual(groups, []);
});

test('flags words next to words or fmt verbs across whitespace and punctuation', () => {
	const groups = groupsFromPatch(
		'internal/proxyinventory/inventory.go',
		`\
@@ -0,0 +1,5 @@
+\t\titem.Reason = fmt.Sprintf("system: %v; offline: %v", systemErr, offlineErr)
+\t\titem.Reason = fmt.Sprintf("system: %v, recorded: %v", systemErr, offlineErr)
+\t\titem.Reason = "system; offline"
+\treturn fmt.Sprintf("%s%s  remaining %s  %s", state, identity, remaining, keys)
+\t\tlines = append(lines, fmt.Sprintf("Networks %d–%d of %d", start+1, end, len(p.rows)))
`,
	);

	assert.deepEqual(groups.map(group => [group.start, group.reasons]), [
		[1, ['semicolon-joined prose']],
		[2, ['stock technical wording']],
		[3, ['semicolon-joined prose']],
		[4, ['stock technical wording']],
		[5, ['em dash']],
	]);
});

test('ignores Go strings with shell syntax', () => {
	const groups = groupsFromPatch(
		'internal/service/terminal.go',
		`\
@@ -0,0 +1,6 @@
+\tscript := "start) run the service ;;"
+\tscript = "if test -e /run/marker then remove the marker; fi"
+\tscript = "remove the marker; exit 1"
+\tscript = "keep the output 2>&1"
+\tscript = "keep the output >/dev/null"
+\tscript = "echo keep the $HOME value"
`,
	);

	assert.deepEqual(groups, []);
});

test('flags prose in Go error and output strings', () => {
	const groups = groupsFromPatch(
		'internal/cli/configure.go',
		`\
@@ -0,0 +1,5 @@
+var ErrNotConfigured = errors.New("udm-iptv is not configured; run udm-iptv install")
+\treturn fmt.Errorf("import the legacy configuration: %w", err)
+\treturn fmt.Sprintf("%s: %s is a %s, not a VLAN.\\n", label, name, kind)
+var errNetworkFormat = errors.New("copy both parts from your provider; do not guess the size")
+\tt.Log("Reinstall standalone using the preserved proxy; then purge")
`,
	);

	assert.deepEqual(groups.map(group => [group.start, group.reasons]), [
		[1, ['semicolon-joined prose']],
		[2, ['stock technical wording']],
		[3, ['"X, not Y"']],
		[4, ['semicolon-joined prose']],
		[5, ['semicolon-joined prose']],
	]);
});

test('scans Markdown prose but skips fenced code', () => {
	const groups = groupsFromPatch(
		'docs/checks.md',
		`\
@@ -0,0 +1,7 @@
+That said, this paragraph is prose.
+
+\`\`\`go
+// This comment uses robust machinery.
+\`\`\`
+
+- Moreover, this item is separate.
`,
	);

	assert.deepEqual(
		groups.map(group => group.reasons),
		[['filler phrase'], ['connective glue']],
	);
});

test('restores Markdown fence state before each diff hunk', () => {
	const source = [
		'# Example',
		'',
		'````markdown',
		'This contains a shorter ``` marker.',
		'Still inside the fence.',
		'That said, this is code-fence content.',
		'````',
	].join('\n');
	const patch = [
		'@@ -5,0 +6,1 @@',
		'+That said, this is code-fence content.',
	].join('\n');

	assert.deepEqual(groupsFromPatch('docs/checks.md', patch, source), []);
});

test('ignores unsupported file types', () => {
	const groups = groupsFromPatch(
		'fixture.txt',
		`\
@@ -0,0 +1,3 @@
+// one
+// two
+// three
`,
	);

	assert.deepEqual(groups, []);
});

test('uses opaque location-specific marker keys', () => {
	const groups = groupsFromPatch(
		'docs/design notes.md',
		`\
@@ -0,0 +1,1 @@
+That said, repeated prose.
@@ -9,0 +10,1 @@
+That said, repeated prose.
`,
	);

	const keys = groups.map(keyFor);
	assert.equal(keys.length, 2);
	assert.match(keys[0], /^[a-f0-9]{16}$/);
	assert.match(keys[1], /^[a-f0-9]{16}$/);
	assert.notEqual(keys[0], keys[1]);
});

test('tailors advice to the finding and keeps contributor guidance in a sub footer', () => {
	const group = { path: 'rule.go', start: 1, end: 3, text: '// Explanation', reasons: ['3 lines'] };
	const lengthBody = bodyFor(group);
	const consequenceBody = bodyFor({ ...group, reasons: ['counterfactual justification'] });

	assert.match(lengthBody, /length-only flag/);
	assert.doesNotMatch(consequenceBody, /length-only flag/);
	assert.match(consequenceBody, /consequence or failure mode/);
	assert.match(consequenceBody, /<sub>[^<]*advisory[^<]*resolve this thread[^<]*<\/sub>/);
	assert.match(consequenceBody, /<br><sub>Any AI agents[^<]*justify the closure with a reply[^<]*<\/sub>$/);
});

test('combines different advice and deduplicates equivalent contrast advice', () => {
	const group = {
		path: 'rule.go',
		start: 1,
		end: 3,
		text: '// Explanation',
		reasons: ['3 lines', '"X instead of Y"', '"X rather than Y"'],
	};
	const body = bodyFor(group);

	assert.equal(body.split('\n').filter(line => line.startsWith('- ')).length, 2);
	assert.match(body, /length-only flag/);
	assert.match(body, /comparison explains a real constraint/);
});

/** @param {string} path @param {string} source */
const added = (path, source) => ({
	path,
	source,
	patch: `@@ -0,0 +1,${source.split('\n').length} @@\n${source.split('\n').map(line => `+${line}`).join('\n')}`,
});
const reviewFiles = [
	added(
		'docs/first.md',
		'That said, the cache stores values.\nRead the cached entry.\n\n\nMoreover, refresh the entry.',
	),
	added('docs/second.md', 'Use the cache rather than fetching again.'),
];
const firstGroup = {
	path: 'docs/first.md',
	start: 1,
	end: 2,
	text: 'That said, the cache stores values.\nRead the cached entry.',
	reasons: ['filler phrase'],
};

const cleanCommit = { sha: 'c'.repeat(40), commit: { message: 'docs: add a policy\n\nPlain body.' } };
const flaggedCommit = { sha: 'b'.repeat(40), commit: { message: 'Keep the origin serving it\n\nBody.' } };

/** @param {string[]} seenBodies @param {Error[]} submitErrors */
function reviewHarness(
	seenBodies = [],
	submitErrors = [],
	files = reviewFiles,
	commits = [cleanCommit],
	reviews = [],
	/** @type {string[][]} */ comparePages = [],
) {
	const pending = [...submitErrors];
	const compareTotal = comparePages.flat().length;
	const compareCommitsWithBasehead = mock.fn(async (/** @type {{page: number}} */ params) => ({
		data: { total_commits: compareTotal, commits: (comparePages[params.page - 1] ?? []).map(sha => ({ sha })) },
	}));
	const createReview = mock.fn(async (/** @type {ReviewParams} */ params) => {
		const error = pending.shift();
		if (error) throw error;
		return params;
	});
	const sleep = mock.fn(async () => undefined);
	const listCommits = mock.fn();
	const listReviews = mock.fn();
	const dismissReview = mock.fn(async params => params);
	const warning = mock.fn();
	const info = mock.fn();
	const setFailed = mock.fn();
	const error = mock.fn();
	const state = { headRefOid: 'a'.repeat(40) };
	const graphql = mock.fn(async (/** @type {string} */ _query) => ({
		repository: {
			pullRequest: {
				headRefOid: state.headRefOid,
				reviewThreads: {
					pageInfo: { hasNextPage: false, endCursor: null },
					nodes: seenBodies.map((body, i) => ({
						id: `thread-${i}`,
						isResolved: false,
						path: 'docs/first.md',
						comments: { nodes: [{ body, viewerDidAuthor: true }] },
					})),
				},
			},
		},
	}));
	const paginate = mock.fn(async (/** @type {unknown} */ fn) => {
		if (fn === listCommits) return commits;
		if (fn === listReviews) return reviews;
		return [];
	});
	const args = {
		github: {
			rest: {
				pulls: { listCommits, listReviews, dismissReview, createReview },
				repos: { compareCommitsWithBasehead },
			},
			paginate,
			graphql,
		},
		context: {
			repo: { owner: 'owner', repo: 'repo' },
			serverUrl: 'https://github.com',
			apiUrl: 'https://api.github.com',
			payload: {
				pull_request: {
					number: 42,
					base: { sha: 'd'.repeat(40) },
					head: { sha: 'a'.repeat(40), repo: { full_name: 'owner/repo' } },
					body: 'Plain description.',
				},
			},
		},
		core: { warning, info, setFailed, error },
		files,
	};
	return {
		args: /** @type {Parameters<typeof run>[0]} */ (/** @type {unknown} */ (args)),
		paginate,
		compareCommitsWithBasehead,
		state,
		createReview,
		dismissReview,
		warning,
		info,
		setFailed,
		error,
		graphql,
		sleep,
	};
}

/** @param {string} message @param {string | undefined} retryAfter */
const limitError = (message, retryAfter) =>
	Object.assign(new Error(message), {
		status: 403,
		response: { headers: retryAfter === undefined ? {} : { 'retry-after': retryAfter } },
	});

/** @param {ReturnType<typeof reviewHarness>} h */
const requestedChanges = h =>
	h.createReview.mock.calls.map(call => call.arguments[0]).filter(params => params.event === 'REQUEST_CHANGES');

test('requests changes for commit messages and the description, fails the job, and clears itself', async () => {
	const h = reviewHarness([], [], [], [flaggedCommit, cleanCommit]);
	h.args.context.payload.pull_request.body = 'Describes the change, not the diff.';
	await run(h.args, h.sleep);

	const [review, ...others] = requestedChanges(h);
	assert.equal(others.length, 0);
	assert.equal(h.createReview.mock.callCount(), 1);
	assert.equal(review.commit_id, 'a'.repeat(40));
	assert.equal(review.comments, undefined);
	assert.match(review.body, /^<!-- actionlint-comment-cop:prose -->/);
	assert.match(
		review.body,
		/^Commit https:\/\/github\.com\/owner\/repo\/commit\/b{40}, flagged for: participial post-modifier, stock technical wording\.\n\n> Keep the origin serving it\n\n<details>\n<summary>body<\/summary>\n\n> Body\.\n<\/details>\n\nWrite a possessive/m,
	);
	assert.match(
		review.body,
		/^pull request description, flagged for: "X, not Y"\.\n\n<details>\n<summary>description<\/summary>\n\n> Describes the change, not the diff\.\n<\/details>\n\nCheck whether/m,
	);
	assert.doesNotMatch(review.body, /ccccccc/);
	assert.deepEqual(h.setFailed.mock.calls[0].arguments, [
		'Comment Cop: 2 finding(s) in the commit messages or the description.',
	]);
	assert.match(h.info.mock.calls[0].arguments[0], /2 in commit messages and the description/);

	const existing = [{ id: 7, state: 'CHANGES_REQUESTED', body: review.body }];
	const unchanged = reviewHarness([], [], [], [flaggedCommit, cleanCommit], existing);
	unchanged.args.context.payload.pull_request.body = 'Describes the change, not the diff.';
	await run(unchanged.args, unchanged.sleep);
	assert.equal(requestedChanges(unchanged).length, 0);
	assert.equal(unchanged.dismissReview.mock.callCount(), 0);
	assert.equal(unchanged.setFailed.mock.callCount(), 1);

	const clean = reviewHarness([], [], [], [cleanCommit], existing);
	await run(clean.args, clean.sleep);
	assert.equal(requestedChanges(clean).length, 0);
	assert.deepEqual(clean.dismissReview.mock.calls[0].arguments[0], {
		owner: 'owner',
		repo: 'repo',
		pull_number: 42,
		review_id: 7,
		message: 'Comment Cop: the commit messages and the description are clean.',
	});
	assert.equal(clean.setFailed.mock.callCount(), 0);
	assert.equal(proseBody([]).startsWith('<!-- actionlint-comment-cop:prose -->'), true);
});

const laterFlaggedCommit = {
	sha: 'e'.repeat(40),
	commit: { message: 'Keep the cache that the loader fills\n\nBody.' },
};
const pushBefore = 'f'.repeat(40);

/** @param {string[][]} comparePages @param {{action: string, before?: string}} event */
async function pushRun(comparePages, event) {
	const h = reviewHarness([], [], [], [flaggedCommit, cleanCommit, laterFlaggedCommit], [], comparePages);
	Object.assign(h.args.context.payload, event);
	await run(h.args, h.sleep);
	return h;
}

test('a push has only the pull request commits it added scanned', async () => {
	const baseCommit = '9'.repeat(40);
	const h = await pushRun([[cleanCommit.sha, baseCommit, laterFlaggedCommit.sha]], {
		action: 'synchronize',
		before: pushBefore,
	});
	assert.deepEqual(h.compareCommitsWithBasehead.mock.calls.map(call => call.arguments[0]), [
		{ owner: 'owner', repo: 'repo', basehead: `${pushBefore}...${'a'.repeat(40)}`, per_page: 100, page: 1 },
	]);
	const [review] = requestedChanges(h);
	assert.match(review.body, /commit\/e{40}/);
	assert.doesNotMatch(review.body, /commit\/b{40}/);
	assert.deepEqual(h.setFailed.mock.calls[0].arguments, [
		'Comment Cop: 1 finding(s) in the commit messages or the description.',
	]);
});

test('a push that adds only clean commits passes over earlier flagged commits', async () => {
	const h = await pushRun([[cleanCommit.sha]], { action: 'synchronize', before: pushBefore });
	assert.equal(requestedChanges(h).length, 0);
	assert.equal(h.setFailed.mock.callCount(), 0);
});

test('a push comparison reads every page', async () => {
	const filler = Array.from({ length: 100 }, (_, index) => index.toString(16).padStart(40, '0'));
	const h = await pushRun([filler, [laterFlaggedCommit.sha]], { action: 'synchronize', before: pushBefore });
	assert.deepEqual(h.compareCommitsWithBasehead.mock.calls.map(call => call.arguments[0].page), [1, 2]);
	assert.match(requestedChanges(h)[0].body, /commit\/e{40}/);
});

test('a pull request opened by a bot passes without a scan', async () => {
	const h = reviewHarness([], [], reviewFiles, [flaggedCommit]);
	h.args.context.payload.pull_request.body = 'This PR contains the following updates, not a summary.';
	Object.assign(h.args.context.payload.pull_request, { user: { login: 'renovate[bot]', type: 'Bot' } });
	await run(h.args, h.sleep);
	assert.equal(h.graphql.mock.callCount(), 0);
	assert.equal(h.paginate.mock.callCount(), 0);
	assert.equal(h.createReview.mock.callCount(), 0);
	assert.equal(h.setFailed.mock.callCount(), 0);
	assert.deepEqual(h.info.mock.calls[0].arguments, ['Comment Cop: skipped pull request #42 by renovate[bot].']);

	const person = reviewHarness([], [], [], [flaggedCommit]);
	Object.assign(person.args.context.payload.pull_request, { user: { login: 'someone', type: 'User' } });
	await run(person.args, person.sleep);
	assert.equal(requestedChanges(person).length, 1);
});

test('a fork pull request reports findings as annotations', async () => {
	const h = reviewHarness([], [], reviewFiles, [flaggedCommit]);
	Object.assign(h.args.context.payload.pull_request.head, { repo: { full_name: 'contributor/repo' } });
	await run(h.args, h.sleep);
	assert.equal(h.createReview.mock.callCount(), 0);
	assert.equal(h.dismissReview.mock.callCount(), 0);
	const annotated = h.warning.mock.calls.map(call => call.arguments[1]);
	assert.deepEqual(annotated[0], { title: 'Comment Cop', file: 'docs/first.md', startLine: 1, endLine: 2 });
	assert.equal(annotated.length, 3);
	assert.equal(h.error.mock.callCount(), 1);
	assert.match(
		h.error.mock.calls[0].arguments[0],
		/^Commit https:\/\/github\.com\/owner\/repo\/commit\/b{40}, flagged for: /,
	);
	assert.deepEqual(h.setFailed.mock.calls[0].arguments, [
		'Comment Cop: 1 finding(s) in the commit messages or the description.',
	]);

	const clean = reviewHarness([], [], [], [cleanCommit]);
	clean.args.context.payload.pull_request.head.repo = null;
	await run(clean.args, clean.sleep);
	assert.equal(clean.createReview.mock.callCount(), 0);
	assert.equal(clean.setFailed.mock.callCount(), 0);
	assert.deepEqual(clean.info.mock.calls.at(-1)?.arguments, [
		'Comment Cop: 0 annotated, 0 in commit messages and the description.',
	]);
});

test('opening, reopening and a push without a usable before scan every commit', async () => {
	for (
		const event of [
			{ action: 'opened' },
			{ action: 'reopened', before: pushBefore },
			{ action: 'synchronize' },
			{ action: 'synchronize', before: '0'.repeat(40) },
		]
	) {
		const h = await pushRun([[cleanCommit.sha]], event);
		assert.equal(h.compareCommitsWithBasehead.mock.callCount(), 0, JSON.stringify(event));
		const [review] = requestedChanges(h);
		assert.match(review.body, /commit\/b{40}/);
		assert.match(review.body, /commit\/e{40}/);
	}
});

test('quotes a bodiless commit subject without a details block', () => {
	const body = proseBody(commitFindings('Commit https://github.com/owner/repo/commit/1', 'Keep the origin serving it'));
	assert.match(body, /\.\n\n> Keep the origin serving it\n\nWrite a possessive/);
	assert.doesNotMatch(body, /<details>/);
});

test('posts prose findings and inline comments as one review', async () => {
	const h = reviewHarness([], [], reviewFiles, [flaggedCommit]);
	await run(h.args, h.sleep);

	assert.equal(h.createReview.mock.callCount(), 1);
	const params = h.createReview.mock.calls[0].arguments[0];
	assert.equal(params.event, 'REQUEST_CHANGES');
	assert.match(params.body, /^<!-- actionlint-comment-cop:prose -->/);
	assert.ok(params.comments);
	assert.equal(params.comments.length, 3);
	assert.match(h.info.mock.calls[0].arguments[0], /3 posted, .*1 in commit messages/);

	const existing = [{ id: 7, state: 'CHANGES_REQUESTED', body: params.body }];
	const again = reviewHarness([], [], reviewFiles, [flaggedCommit], existing);
	await run(again.args, again.sleep);
	assert.equal(again.createReview.mock.callCount(), 1);
	assert.equal(again.dismissReview.mock.calls[0].arguments[0].review_id, 7);
	assert.equal(again.dismissReview.mock.calls[0].arguments[0].message, 'Comment Cop: superseded.');
});

test('waits for retry-after and posts the review once GitHub allows it', async () => {
	const h = reviewHarness([], [limitError('You have exceeded a secondary rate limit', '30')]);
	await run(h.args, h.sleep);

	assert.equal(h.createReview.mock.callCount(), 2);
	assert.deepEqual(h.sleep.mock.calls[0].arguments, [30_000]);
	assert.deepEqual(h.warning.mock.calls[0].arguments, [
		'GitHub asked Comment Cop to wait 30s before posting its review.',
	]);
	assert.equal(h.setFailed.mock.callCount(), 0);
	assert.match(h.info.mock.calls[0].arguments[0], /3 posted/);
});

test('falls back to a minute when the limit response names no retry-after', async () => {
	const h = reviewHarness([], [limitError('You have exceeded a secondary rate limit', undefined)]);
	await run(h.args, h.sleep);

	assert.deepEqual(h.sleep.mock.calls[0].arguments, [60_000]);
	assert.equal(h.createReview.mock.callCount(), 2);
});

/** @param {number} count */
const manyFiles = count =>
	Array.from({ length: count }, (_, i) => added(`docs/page-${i}.md`, 'Use the cache rather than fetching again.'));

test('posts inline comments in paced batches of twenty behind the verdict', async () => {
	const h = reviewHarness([], [], manyFiles(45), [flaggedCommit]);
	await run(h.args, h.sleep);

	const params = h.createReview.mock.calls.map(call => call.arguments[0]);
	assert.deepEqual(params.map(p => [p.event, p.comments?.length]), [
		['REQUEST_CHANGES', 20],
		['COMMENT', 20],
		['COMMENT', 5],
	]);
	assert.match(params[0].body, /^<!-- actionlint-comment-cop:prose -->/);
	assert.equal(params[1].body, 'Comment Cop, part 2 of 3.');
	assert.equal(params[2].body, 'Comment Cop, part 3 of 3.');
	assert.deepEqual(h.sleep.mock.calls.map(call => call.arguments), [[20_000], [20_000]]);
	assert.match(h.info.mock.calls[0].arguments[0], /45 posted, 0 left for the next run/);
});

test('stops after a refused batch and leaves the rest for the next run', async () => {
	const limit = limitError('You have exceeded a secondary rate limit', '5');
	const h = reviewHarness([], [undefined, limit, limit], manyFiles(45));
	await run(h.args, h.sleep);

	assert.equal(h.createReview.mock.callCount(), 3);
	assert.deepEqual(h.sleep.mock.calls.map(call => call.arguments), [[20_000], [5_000]]);
	assert.equal(h.setFailed.mock.callCount(), 1);
	assert.match(h.info.mock.calls[0].arguments[0], /20 posted, 25 left for the next run/);
});

test('fails the job and keeps the open review when the retry is refused too', async () => {
	const limit = limitError('You have exceeded a secondary rate limit', '5');
	const existing = [{ id: 7, state: 'CHANGES_REQUESTED', body: 'stale' }];
	const h = reviewHarness([], [limit, limit], reviewFiles, [flaggedCommit], existing);
	await run(h.args, h.sleep);

	assert.equal(h.createReview.mock.callCount(), 2);
	assert.equal(h.dismissReview.mock.callCount(), 0);
	assert.deepEqual(h.setFailed.mock.calls[0].arguments, [
		'Could not submit Comment Cop review after waiting: You have exceeded a secondary rate limit',
	]);
	assert.match(h.info.mock.calls[0].arguments[0], /0 posted/);
});

test('submits comments across files and line ranges in one review', async () => {
	const h = reviewHarness();
	await run(h.args);

	assert.equal(h.createReview.mock.callCount(), 1);
	const params = h.createReview.mock.calls[0].arguments[0];
	assert.deepEqual(params, {
		owner: 'owner',
		repo: 'repo',
		pull_number: 42,
		commit_id: 'a'.repeat(40),
		event: 'COMMENT',
		body: 'Please review the flagged wording in the inline comments.',
		comments: [
			{
				path: 'docs/first.md',
				line: 2,
				side: 'RIGHT',
				body: bodyFor({ ...firstGroup, matches: wordingMatches(firstGroup.text) }),
				start_line: 1,
				start_side: 'RIGHT',
			},
			{
				path: 'docs/first.md',
				line: 5,
				side: 'RIGHT',
				body: bodyFor({
					...firstGroup,
					start: 5,
					end: 5,
					text: 'Moreover, refresh the entry.',
					reasons: ['connective glue'],
					matches: wordingMatches('Moreover, refresh the entry.'),
				}),
			},
			{
				path: 'docs/second.md',
				line: 1,
				side: 'RIGHT',
				body: bodyFor({
					path: 'docs/second.md',
					start: 1,
					end: 1,
					text: 'Use the cache rather than fetching again.',
					reasons: ['"X rather than Y"'],
					matches: wordingMatches('Use the cache rather than fetching again.'),
				}),
			},
		],
	});
	assert.equal(h.warning.mock.callCount(), 0);
	assert.match(h.info.mock.calls[0].arguments[0], /3 posted/);

	assert.ok(params.comments);
	const rerun = reviewHarness(params.comments.map(comment => comment.body));
	await run(rerun.args);
	assert.equal(rerun.createReview.mock.callCount(), 0);
	assert.equal(rerun.graphql.mock.callCount(), 1);
});

test('excludes existing findings from the next review', async () => {
	const h = reviewHarness([bodyFor(firstGroup)]);
	await run(h.args);

	assert.equal(h.createReview.mock.callCount(), 1);
	const params = h.createReview.mock.calls[0].arguments[0];
	assert.ok(params.comments);
	assert.deepEqual(params.comments.map(({ path, line }) => ({ path, line })), [
		{ path: 'docs/first.md', line: 5 },
		{ path: 'docs/second.md', line: 1 },
	]);
});

test('does not submit an empty review when the diff has no findings', async () => {
	const h = reviewHarness([], undefined, []);
	await run(h.args);

	assert.equal(h.createReview.mock.callCount(), 0);
	assert.match(h.info.mock.calls[0].arguments[0], /0 posted/);
});

test('fails the job on a refused review without retrying', async () => {
	const h = reviewHarness([], [new Error('Review rejected')]);
	await run(h.args, h.sleep);

	assert.equal(h.createReview.mock.callCount(), 1);
	assert.equal(h.sleep.mock.callCount(), 0);
	assert.deepEqual(h.setFailed.mock.calls[0].arguments, ['Could not submit Comment Cop review: Review rejected']);
	assert.match(h.info.mock.calls[0].arguments[0], /0 posted/);
});

test('leaves threads open when the event head is behind the pull request head', async () => {
	const newer = bodyFor({
		path: 'docs/first.md',
		start: 9,
		end: 9,
		text: 'Moreover, a newer push added this.',
		reasons: ['connective glue'],
	});
	const h = reviewHarness([newer]);
	h.state.headRefOid = 'e'.repeat(40);
	await run(h.args);

	assert.deepEqual(h.graphql.mock.calls.filter(call => call.arguments[0].includes('resolveReviewThread')), []);
	assert.equal(h.createReview.mock.callCount(), 0);
	assert.equal(h.paginate.mock.callCount(), 0);
	assert.deepEqual(h.info.mock.calls.map(call => call.arguments[0]), [
		`Comment Cop: skipped event head ${'a'.repeat(40)}, pull request head is ${'e'.repeat(40)}.`,
	]);

	const current = reviewHarness([newer]);
	await run(current.args);
	assert.equal(current.graphql.mock.calls.filter(call => call.arguments[0].includes('resolveReviewThread')).length, 1);
});

/** @param {import('node:test').TestContext} t */
function gitOrigin(t) {
	const directory = mkdtempSync(join(tmpdir(), 'comment-cop-'));
	t.after(() => rmSync(directory, { recursive: true, force: true }));
	const origin = join(directory, 'origin');
	mkdirSync(origin);
	/** @param {string[]} args */
	const git = args =>
		execFileSync('git', ['-C', origin, ...args], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
	git(['init', '--quiet', '--initial-branch=master', '--template=']);
	for (
		const [key, value] of [
			['user.name', 'Test'],
			['user.email', 'test@example.invalid'],
			['commit.gpgsign', 'false'],
			['core.hooksPath', join(directory, 'no-hooks')],
		]
	) {
		git(['config', key, value]);
	}
	/** @param {{[name: string]: string}} files */
	const commit = files => {
		for (const [name, source] of Object.entries(files)) {
			mkdirSync(dirname(join(origin, name)), { recursive: true });
			writeFileSync(join(origin, name), source);
		}
		git(['add', '--all']);
		git(['commit', '--quiet', '--allow-empty', '--message', 'Change']);
		return git(['rev-parse', 'HEAD']);
	};
	/** @param {string} baseSha @param {string} headSha @param {number} [maxBuffer] */
	const read = (baseSha, headSha, maxBuffer) =>
		readPullRequestFiles({ directory: join(directory, 'work'), repositoryUrl: origin, baseSha, headSha, maxBuffer });
	return { directory, git, commit, read };
}

test('reads a fork diff through Git objects without checking out pull request code', t => {
	const { directory, git, commit, read } = gitOrigin(t);
	const ancestor = commit({ 'shared.md': 'Initial text.\n' });
	const baseSha = commit({ 'base-only.md': 'Base branch update.\n' });
	git(['checkout', '--quiet', '-b', 'contribution', ancestor]);
	const path = '[special] with spaces.md';
	const source = '```go\n// That said, example code is excluded.\n```\n\nThat said, scan this prose.\n';
	const first = read(baseSha, commit({ [path]: source, 'vendor/lib.go': '// That said, vendored.\n' }));
	assert.deepEqual(first.map(file => [file.path, file.source]), [[path, source]]);
	assert.deepEqual(groupsFromPatch(path, first[0].patch, source).map(group => group.start), [5]);
	assert.deepEqual(read(baseSha, git(['rev-parse', 'HEAD'])), first);
	const objects = join(directory, 'work', 'repository.git');
	assert.equal(git(['--git-dir', objects, 'rev-parse', '--is-bare-repository']), 'true');
	assert.doesNotMatch(readFileSync(join(objects, 'config'), 'utf8'), /extraheader|token|\[remote/);
	git(['rm', '--quiet', path]);
	const updated = read(baseSha, commit({ 'replacement.md': 'Moreover, scan the replacement.\n' }));
	assert.deepEqual(updated.map(file => file.path), ['replacement.md']);
});

test('rejects an invalid Git revision before fetching', () => {
	const options = {
		directory: 'unused',
		repositoryUrl: 'unused',
		baseSha: '--upload-pack=bad',
		headSha: 'a'.repeat(40),
	};
	assert.throws(() => readPullRequestFiles(options), /full Git commit SHA/);
});

test('reads every source and patch in a large diff with Unicode and binary files', t => {
	const { commit, read } = gitOrigin(t);
	const baseSha = commit({});
	/** @type {{[name: string]: string}} */
	const expected = { '[binary] with spaces.md': 'Binary\0content\n' };
	for (let index = 0; index < 1_000; index++) {
		expected[`file-${String(index).padStart(4, '0')}.md`] =
			`That said, café 😀 ${index}.\n\ndiff --git this is prose\n`;
	}
	const files = read(baseSha, commit({ ...expected, 'unsupported.txt': 'Not a scanned file.' }));
	assert.deepEqual(Object.fromEntries(files.map(file => [file.path, file.source])), expected);
	for (const { path, patch, source } of files.filter(file => file.path.startsWith('file-'))) {
		assert.deepEqual(groupsFromPatch(path, patch, source).map(group => group.start), [1]);
	}
});

const unicodeLine = 'That said, café 😀.\n';
/** @param {string} first */
const blobs = first =>
	Object.fromEntries([0, 1, 2, 3].map(index => [`file-${index}.md`, first + unicodeLine.repeat(399)]));
for (
	const [scenario, base, head] of /** @type {Array<[string, {[name: string]: string}, {[name: string]: string}]>} */ ([
		['unsupported patch', {}, { 'small.md': unicodeLine, 'unsupported.txt': unicodeLine.repeat(4_000) }],
		['combined blobs', blobs('Old text.\n'), blobs(unicodeLine)],
		['single patch and blob', {}, { 'large.md': unicodeLine.repeat(4_000) }],
	])
) {
	test(`reads scanned files beyond the subprocess buffer limit: ${scenario}`, t => {
		const { directory, commit, read } = gitOrigin(t);
		const files = read(commit(base), commit(head), 16 * 1_024);
		const scanned = Object.entries(head).filter(([name]) => name.endsWith('.md'));
		assert.deepEqual(files.map(({ path, source }) => [path, source]), scanned);
		for (const { path, patch, source } of files) {
			const before = (base[path] ?? '').split('\n');
			assert.deepEqual(
				patch.split('\n').filter(row => row.startsWith('+') && !row.startsWith('+++')).map(row => row.slice(1)),
				source.trimEnd().split('\n').filter((row, index) => row !== before[index]),
			);
		}
		assert.deepEqual(readdirSync(join(directory, 'work')), ['repository.git']);
	});
}
