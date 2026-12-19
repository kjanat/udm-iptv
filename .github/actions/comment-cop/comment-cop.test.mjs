import assert from 'node:assert/strict';
import test, { mock } from 'node:test';

import run, {
	bodyFor,
	commitFindings,
	groupsFromPatch,
	keyFor,
	proseBody,
	proseFindings,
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

const reviewFiles = [
	{
		filename: 'docs/first.md',
		status: 'modified',
		contents_url: 'first',
		patch:
			'@@ -0,0 +1,5 @@\n+That said, the cache stores values.\n+Read the cached entry.\n+\n+\n+Moreover, refresh the entry.',
	},
	{
		filename: 'docs/second.md',
		status: 'modified',
		contents_url: 'second',
		patch: '@@ -0,0 +1,1 @@\n+Use the cache rather than fetching again.',
	},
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
	const listFiles = mock.fn();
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
		if (fn === listFiles) return files;
		if (fn === listCommits) return commits;
		if (fn === listReviews) return reviews;
		return [];
	});
	const request = mock.fn(async (/** @type {string} */ _url) => ({ data: 'Plain Markdown with no code fences.' }));
	const args = {
		github: {
			rest: {
				pulls: { listFiles, listCommits, listReviews, dismissReview, createReview },
				repos: { compareCommitsWithBasehead },
			},
			paginate,
			request,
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
	};
	return {
		args: /** @type {Parameters<typeof run>[0]} */ (/** @type {unknown} */ (args)),
		paginate,
		listFiles,
		compareCommitsWithBasehead,
		request,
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
	Array.from({ length: count }, (_, i) => ({
		filename: `docs/page-${i}.md`,
		status: 'modified',
		contents_url: `page-${i}`,
		patch: '@@ -0,0 +1,1 @@\n+Use the cache rather than fetching again.',
	}));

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

const freeFiles = [
	...reviewFiles,
	{ filename: 'cmd/two words/main.go', status: 'added', contents_url: 'main', patch: '@@ -0,0 +1,1 @@\n+package main' },
	{
		filename: '.github/workflows/ci.yml',
		status: 'modified',
		contents_url: 'ci',
		patch: '@@ -1,0 +2,1 @@\n+# Run the tests.',
	},
	{ filename: 'docs/old.md', status: 'removed', contents_url: 'old' },
	{ filename: 'docs/diagram.md', status: 'modified', contents_url: 'diagram' },
];

/** @param {typeof freeFiles} files */
const diffFor = files =>
	files.map(({ filename: name, status, patch }) => {
		const tab = name.includes(' ') ? '\t' : '';
		if (status === 'removed') {
			return `diff --git a/${name} b/${name}\ndeleted file mode 100644\nindex 1111111..0000000\n--- a/${name}\n+++ /dev/null\n@@ -1 +0,0 @@\n-gone`;
		}
		if (patch === undefined) {
			return `diff --git a/${name} b/${name}\nindex 1111111..2222222 100644\nBinary files a/${name} and b/${name} differ`;
		}
		return `diff --git a/${name} b/${name}\nindex 1111111..2222222 100644\n--- a/${name}${tab}\n+++ b/${name}${tab}\n${patch}`;
	}).join('\n') + '\n';

const DIFF_URL = `https://github.com/owner/repo/compare/${'d'.repeat(40)}...${'a'.repeat(40)}.diff`;
const RAW_URL = `https://raw.githubusercontent.com/owner/repo/${'a'.repeat(40)}/`;
const API_URL = 'https://api.github.com/repos/owner/repo/contents/';
const SOURCE = 'Plain Markdown with no code fences.';
const sourcePaths = ['docs/first.md', 'docs/second.md', 'cmd/two%20words/main.go'];

/** @param {import('node:test').TestContext} t @param {(url: string) => Promise<Response>} respond */
const stubFetch = (t, respond) =>
	t.mock.method(globalThis, 'fetch', async (/** @type {string} */ url, /** @type {RequestInit} */ init) => {
		assert.ok(init.signal instanceof AbortSignal);
		return respond(url);
	});

/** @param {string} url */
const serveFree = async url => {
	if (url === DIFF_URL) return new Response(diffFor(freeFiles), { status: 200 });
	if (url.startsWith(RAW_URL)) return new Response(SOURCE, { status: 200 });
	throw new Error(`unexpected fetch ${url}`);
};

/** @param {ReturnType<typeof reviewHarness>} h */
const apiCalls = h => ({
	listFiles: h.paginate.mock.calls.filter(call => call.arguments[0] === h.listFiles).length,
	contents: h.request.mock.calls.map(call => call.arguments[0]),
});

const UNPATCHED = 'No patch available for docs/diagram.md; skipping comment scan.';

/** @param {ReturnType<typeof reviewHarness>} h */
const fallbacks = h =>
	h.warning.mock.calls.map(call => call.arguments[0]).filter(message => message !== UNPATCHED).length;

/** @param {ReturnType<typeof reviewHarness>} h */
const reviewsOf = h => h.createReview.mock.calls.map(call => call.arguments[0]);

/** @param {boolean} isPrivate @param {string[]} [seenBodies] */
function visibilityHarness(isPrivate, seenBodies = []) {
	const h = reviewHarness(seenBodies, [], freeFiles);
	Object.assign(h.args.context.payload, { repository: { private: isPrivate } });
	return h;
}

test('reads a public pull request without listFiles or contents API calls', async t => {
	const fetch = stubFetch(t, serveFree);
	const h = visibilityHarness(false);
	await run(h.args);

	assert.deepEqual(apiCalls(h), { listFiles: 0, contents: [] });
	assert.deepEqual(fetch.mock.calls.map(call => call.arguments[0]), [
		DIFF_URL,
		...sourcePaths.map(path => RAW_URL + path),
	]);
	assert.deepEqual(h.warning.mock.calls.map(call => call.arguments[0]), [UNPATCHED]);

	const api = visibilityHarness(true);
	await run(api.args);
	assert.equal(reviewsOf(h).length, 1);
	assert.deepEqual(reviewsOf(h), reviewsOf(api));
});

test('reads a private pull request through the API without free fetches', async t => {
	const fetch = stubFetch(t, serveFree);
	const h = visibilityHarness(true);
	await run(h.args);

	assert.equal(fetch.mock.callCount(), 0);
	assert.deepEqual(apiCalls(h), { listFiles: 1, contents: ['first', 'second', 'main'] });
	assert.deepEqual(h.warning.mock.calls.map(call => call.arguments[0]), [UNPATCHED]);
});

test('falls back to the API when a free fetch fails', async t => {
	/** @type {Array<[string, () => Promise<Response>]>} */
	const failures = [
		['a 503 answer', async () => new Response('busy', { status: 503 })],
		['a network error', () => Promise.reject(new TypeError('fetch failed'))],
		['a timeout', () => Promise.reject(new DOMException('The operation was aborted due to timeout', 'TimeoutError'))],
	];
	for (const [name, fail] of failures) {
		await t.test(`diff and sources after ${name}`, async t => {
			const fetch = stubFetch(t, fail);
			const h = visibilityHarness(false);
			await run(h.args);

			assert.equal(fetch.mock.callCount(), 1 + sourcePaths.length);
			assert.deepEqual(apiCalls(h), { listFiles: 1, contents: ['first', 'second', 'main'] });
			assert.equal(fallbacks(h), 1 + sourcePaths.length);
			assert.equal(h.setFailed.mock.callCount(), 0);
			assert.equal(reviewsOf(h)[0].comments?.length, 3);
		});
		await t.test(`sources after ${name}`, async t => {
			stubFetch(t, url => url === DIFF_URL ? serveFree(url) : fail());
			const h = visibilityHarness(false);
			await run(h.args);

			assert.deepEqual(apiCalls(h), {
				listFiles: 0,
				contents: sourcePaths.map(path => `${API_URL}${path}?ref=${'a'.repeat(40)}`),
			});
			assert.equal(fallbacks(h), sourcePaths.length);
			assert.equal(h.setFailed.mock.callCount(), 0);
			assert.equal(reviewsOf(h)[0].comments?.length, 3);
		});
	}
});

test('falls back to listFiles when the diff answer holds no file headers', async t => {
	stubFetch(
		t,
		url => url === DIFF_URL ? Promise.resolve(new Response('<!DOCTYPE html>\n', { status: 200 })) : serveFree(url),
	);
	const h = visibilityHarness(false);
	await run(h.args);

	assert.deepEqual(apiCalls(h), { listFiles: 1, contents: [] });
	assert.equal(fallbacks(h), 1);
	assert.equal(reviewsOf(h)[0].comments?.length, 3);
});

test('reads the diff of the event revision after a newer push', async t => {
	const newer = [
		...freeFiles,
		{
			filename: 'docs/third.md',
			status: 'added',
			contents_url: 'third',
			patch: '@@ -0,0 +1,1 @@\n+Moreover, a newer push added this.',
		},
	];
	const fetch = stubFetch(t, async url => {
		if (url === 'https://github.com/owner/repo/pull/42.diff') return new Response(diffFor(newer), { status: 200 });
		return serveFree(url);
	});
	const h = visibilityHarness(false);
	await run(h.args);

	assert.equal(fetch.mock.calls[0].arguments[0], DIFF_URL);
	assert.deepEqual(reviewsOf(h)[0].comments?.map(comment => comment.path), [
		'docs/first.md',
		'docs/first.md',
		'docs/second.md',
	]);
});

test('leaves threads open when the event head is behind the pull request head', async t => {
	const fetch = stubFetch(t, serveFree);
	const newer = bodyFor({
		path: 'docs/first.md',
		start: 9,
		end: 9,
		text: 'Moreover, a newer push added this.',
		reasons: ['connective glue'],
	});
	const h = visibilityHarness(false, [newer]);
	h.state.headRefOid = 'e'.repeat(40);
	await run(h.args);

	assert.deepEqual(h.graphql.mock.calls.filter(call => call.arguments[0].includes('resolveReviewThread')), []);
	assert.equal(h.createReview.mock.callCount(), 0);
	assert.equal(fetch.mock.callCount(), 0);
	assert.deepEqual(apiCalls(h), { listFiles: 0, contents: [] });
	assert.deepEqual(h.info.mock.calls.map(call => call.arguments[0]), [
		`Comment Cop: skipped event head ${'a'.repeat(40)}, pull request head is ${'e'.repeat(40)}.`,
	]);

	const current = visibilityHarness(false, [newer]);
	await run(current.args);
	assert.equal(current.graphql.mock.calls.filter(call => call.arguments[0].includes('resolveReviewThread')).length, 1);
});
