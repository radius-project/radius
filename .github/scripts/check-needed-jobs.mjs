// @ts-check

// Checks the jobs a summary job needs through the Jobs API, one entry per matrix leg. GitHub can report
// needs.<job>.result as success when a matrix leg was cancelled before a runner picked it up, so the needs
// context alone can't tell that every leg ran.
//
// INPUT_NEEDS is toJSON(needs). INPUT_NEEDED_JOBS has one line per expected job, "<needs id>: <job name>".
// A name ending in " / *" matches every job of a reusable workflow call, which differ by event; at least one
// must exist and each must succeed or be skipped. Any other name must exist and succeed. A needed job whose
// result is skipped has nothing to check.

const ATTEMPTS = 5;
const FIRST_DELAY_MS = 2000;

/** @param {string} text */
export function parseNeededJobs(text) {
  /** @type {Map<string, string[]>} */
  const entries = new Map();
  for (const raw of text.split("\n")) {
    const line = raw.trim();
    if (!line) continue;
    const match = /^([A-Za-z_][\w-]*):\s+(\S.*)$/.exec(line);
    if (!match) throw new Error(`invalid NEEDED_JOBS line: ${line}`);
    const [, id, name] = match;
    entries.set(id, [...(entries.get(id) ?? []), name]);
  }
  // Two entries that match the same job would let one job's result count for both.
  const names = [...entries.values()].flat();
  const prefixes = names
    .filter((name) => name.endsWith(" / *"))
    .map((name) => name.slice(0, -1));
  for (const [i, name] of names.entries()) {
    const overlaps =
      names.indexOf(name) !== i ||
      prefixes.some(
        (prefix) => name !== `${prefix}*` && name.startsWith(prefix)
      );
    if (overlaps) throw new Error(`NEEDED_JOBS matches ${name} more than once`);
  }
  return entries;
}

/**
 * Returns the problems found, and whether any of them can clear on a retry (a job not yet completed).
 * @param {Record<string, { result: string }>} needs
 * @param {Map<string, string[]>} entries
 * @param {Array<{ name: string, status: string, conclusion: string | null }>} jobs
 */
export function findProblems(needs, entries, jobs) {
  /** @type {string[]} */
  const problems = [];
  let incomplete = false;
  for (const id of Object.keys(needs)) {
    if (!entries.has(id))
      problems.push(`${id} is needed but has no NEEDED_JOBS entry`);
  }
  for (const [id, names] of entries) {
    if (!(id in needs)) {
      problems.push(`NEEDED_JOBS lists ${id}, which is not needed`);
      continue;
    }
    if (needs[id].result === "skipped") continue;
    for (const name of names) {
      const prefix = name.endsWith(" / *") ? name.slice(0, -1) : undefined;
      const matched = jobs.filter((job) =>
        prefix ? job.name.startsWith(prefix) : job.name === name
      );
      if (matched.length === 0) {
        problems.push(`${name} (${id}) is missing from the run`);
        continue;
      }
      for (const job of matched) {
        if (job.status !== "completed") {
          incomplete = true;
          problems.push(`${job.name} (${id}) is ${job.status}`);
        } else if (!(
          job.conclusion === "success" ||
          (prefix && job.conclusion === "skipped")
        )) {
          problems.push(`${job.name} (${id}) ended ${job.conclusion}`);
        }
      }
    }
  }
  return { problems, incomplete };
}

/**
 * @param {{ github: any, context: any, core: any, sleep?: (ms: number) => Promise<void> }} args
 */
export default async ({
  github,
  context,
  core,
  sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
}) => {
  let needs;
  let entries;
  try {
    needs = JSON.parse(core.getInput("NEEDS"));
    entries = parseNeededJobs(core.getInput("NEEDED_JOBS"));
  } catch (error) {
    core.setFailed(
      `Can't read the needed jobs: ${error instanceof Error ? error.message : error}`
    );
    return;
  }
  const attempt = Number(process.env.GITHUB_RUN_ATTEMPT);
  if (!Number.isInteger(attempt) || attempt < 1) {
    core.setFailed(
      `GITHUB_RUN_ATTEMPT is not a run attempt: ${process.env.GITHUB_RUN_ATTEMPT}`
    );
    return;
  }

  let last = "";
  for (let i = 1; i <= ATTEMPTS; i++) {
    if (i > 1) await sleep(FIRST_DELAY_MS * 2 ** (i - 2));
    let jobs;
    try {
      jobs = await github.paginate(
        github.rest.actions.listJobsForWorkflowRunAttempt,
        {
          ...context.repo,
          run_id: context.runId,
          attempt_number: attempt,
          per_page: 100
        }
      );
    } catch (error) {
      last = `listing the run's jobs failed: ${error instanceof Error ? error.message : error}`;
      core.info(`Attempt ${i} of ${ATTEMPTS}: ${last}`);
      continue;
    }
    const { problems, incomplete } = findProblems(needs, entries, jobs);
    if (problems.length === 0) {
      core.info("Every needed job and matrix leg succeeded or was skipped");
      return;
    }
    last = problems.join("\n");
    if (!incomplete) break;
    core.info(
      `Attempt ${i} of ${ATTEMPTS}: waiting for jobs to complete:\n${last}`
    );
  }
  core.setFailed(`Needed jobs did not all succeed:\n${last}`);
};
