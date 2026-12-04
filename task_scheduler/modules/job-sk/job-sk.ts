/**
 * @module modules/job-sk
 * @description <h2><code>job-sk</code></h2>
 *
 * @evt
 *
 * @attr
 *
 * @example
 */
import { html } from 'lit/html.js';
import { diffDate } from '../../../infra-sk/modules/human';
import { define } from '../../../elements-sk/modules/define';
import { $$ } from '../../../infra-sk/modules/dom';
import { ElementSk } from '../../../infra-sk/modules/ElementSk';
import {
  GetTaskSchedulerService,
  Job,
  TaskSchedulerService,
  GetJobResponse,
  JobStatus,
  CancelJobResponse,
  TaskStatus,
} from '../rpc';
import { jsonOrThrow } from '../../../infra-sk/modules/jsonOrThrow';
import { TaskGraphSk, getTaskDriverUrl } from '../task-graph-sk/task-graph-sk';
import '../task-graph-sk';
import '../../../infra-sk/modules/human-date-sk';
import { taskSummaryRows, TaskSummary } from '../../../infra-sk/modules/task-summary';
import '../../../elements-sk/modules/icons/delete-icon-sk';
import '../../../elements-sk/modules/icons/search-icon-sk';
import '../../../elements-sk/modules/icons/timeline-icon-sk';

export interface FailedTask {
  id: string;
  name: string;
  summary?: TaskSummary;
}

const jobStatusToTextClass = new Map<JobStatus, [string, string]>();
jobStatusToTextClass.set(JobStatus.JOB_STATUS_REQUESTED, ['requested', 'bg-in-progress']);
jobStatusToTextClass.set(JobStatus.JOB_STATUS_IN_PROGRESS, ['in progress', 'bg-in-progress']);
jobStatusToTextClass.set(JobStatus.JOB_STATUS_SUCCESS, ['succeeded', 'bg-success']);
jobStatusToTextClass.set(JobStatus.JOB_STATUS_FAILURE, ['failed', 'bg-failure']);
jobStatusToTextClass.set(JobStatus.JOB_STATUS_MISHAP, ['mishap', 'bg-mishap']);
jobStatusToTextClass.set(JobStatus.JOB_STATUS_CANCELED, ['canceled', 'bg-canceled']);

export class JobSk extends ElementSk {
  private static template = (ele: JobSk) => html`
    <div>
      <h2>Job ${ele.job!.name}</h2>
      <a class="button-like" href="/job/${ele.job!.id}/timeline">
        <timeline-icon-sk></timeline-icon-sk>
        View Timeline
      </a>
      ${ele.job!.status === JobStatus.JOB_STATUS_IN_PROGRESS ||
      ele.job!.status === JobStatus.JOB_STATUS_REQUESTED
        ? html`
            <button id="cancelButton" @click="${() => ele.cancel()}">
              <delete-icon-sk></delete-icon-sk>
              Cancel Job
            </button>
          `
        : html``}
      <table>
        <tr>
          <td>ID</td>
          <td>${ele.job!.id}</td>
          <td></td>
        </tr>
        <tr>
          <td>Name</td>
          <td>${ele.job!.name}</td>
          <td>
            <a href="/jobs/search?name=${encodeURIComponent(ele.job!.name)}" target="_blank">
              <button><search-icon-sk></search-icon-sk>Search Jobs</button>
            </a>
          </td>
        </tr>
        <tr>
          <td>Status</td>
          <td class="${ele.statusClass}">${ele.statusText}</td>
          <td>${ele.job!.statusDetails}</td>
        </tr>
        <tr>
          <td>Requested</td>
          <td>
            <human-date-sk .date="${ele.job!.requestedAt!}"></human-date-sk>
          </td>
          <td></td>
        </tr>
        <tr>
          <td>Created</td>
          <td>
            <human-date-sk .date="${ele.job!.createdAt!}"></human-date-sk>
          </td>
          <td></td>
        </tr>
        ${ele.job!.startedAt && new Date(ele.job!.startedAt).getTime() > 0
          ? html`
              <tr>
                <td>Started</td>
                <td>
                  <human-date-sk .date="${ele.job!.startedAt!}"> </human-date-sk>
                </td>
                <td></td>
              </tr>
            `
          : html``}
        ${ele.job!.finishedAt && new Date(ele.job!.finishedAt).getTime() > 0
          ? html`
              <tr>
                <td>Finished</td>
                <td>
                  <human-date-sk .date="${ele.job!.finishedAt!}"> </human-date-sk>
                </td>
                <td></td>
              </tr>
            `
          : html``}
        <tr>
          <td>Duration</td>
          <td>${ele.duration}</td>
          <td></td>
        </tr>
        <tr>
          <td>Repo</td>
          <td>
            <a href="${ele.job!.repoState!.repo}" target="_blank"> ${ele.job!.repoState!.repo} </a>
          </td>
          <td></td>
        </tr>
        <tr>
          <td>Revision</td>
          <td>
            <a href="${ele.revisionLink}" target="_blank"> ${ele.job!.repoState!.revision} </a>
          </td>
          <td>
            <a
              href="/jobs/search?revision=${encodeURIComponent(ele.job!.repoState!.revision)}"
              target="_blank">
              <button><search-icon-sk></search-icon-sk>Search Jobs</button>
            </a>
          </td>
        </tr>
        ${ele.isTryJob
          ? html`
              <tr>
                <td>Codereview Link</td>
                <td>
                  <a href="${ele.codereviewLink}" target="_blank"> ${ele.codereviewLink} </a>
                </td>
                <td>
                  <a href="${ele.searchByCodeReviewLink()}" target="_blank">
                    <button><search-icon-sk></search-icon-sk>Search Jobs</button>
                  </a>
                </td>
              </tr>
              <tr>
                <td>Codereview Server</td>
                <td>${ele.job!.repoState!.patch!.server}</td>
                <td></td>
              </tr>
              <tr>
                <td>Issue</td>
                <td>${ele.job!.repoState!.patch!.issue}</td>
                <td></td>
              </tr>
              <tr>
                <td>Patchset</td>
                <td>${ele.job!.repoState!.patch!.patchset}</td>
                <td></td>
              </tr>
            `
          : html``}
        ${ele.job!.buildbucketBuildId
          ? html`
              <tr>
                <td>Buildbucket Build</td>
                <td>
                  <a
                    href="https://ci.chromium.org/b/${ele.job!.buildbucketBuildId}"
                    target="_blank">
                    ${ele.job!.buildbucketBuildId}
                  </a>
                </td>
                <td></td>
              </tr>
            `
          : html``}
        <tr>
          <td>Manually forced</td>
          <td>${ele.job!.isForce ? 'true' : 'false'}</td>
          <td></td>
        </tr>
      </table>
    </div>

    <div>
      <h2>Tasks</h2>
      <task-graph-sk task-driver-url="${ele.taskDriverUrl}"></task-graph-sk>
    </div>

    ${ele.failedTasks && ele.failedTasks.length > 0
      ? html`
          <div class="container">
            <h2>Failed Task Summaries</h2>
            <table>
              <thead>
                <tr>
                  <th>Task Name</th>
                  <th>Error Message</th>
                  <th>Analysis</th>
                </tr>
              </thead>
              <tbody>
                ${ele.failedTasks.map(
                  (ft) => html`
                    <tr>
                      <td><a href="/task/${ft.id}" target="_blank">${ft.name}</a></td>
                      <td>
                        ${ft.summary
                          ? html`
                              <table>
                                ${taskSummaryRows(ft.summary)}
                              </table>
                            `
                          : html``}
                      </td>
                    </tr>
                  `
                )}
              </tbody>
            </table>
          </div>
        `
      : html``}
  `;

  private codereviewLink: string = '';

  private duration: string = '';

  private isTryJob: boolean = false;

  private job: Job | null = null;

  private failedTasks: FailedTask[] = [];

  private revisionLink: string = '';

  private _rpc: TaskSchedulerService | null = null;

  private statusClass: string = '';

  private statusText: string = '';

  constructor() {
    super(JobSk.template);
  }

  get jobID(): string {
    return this.getAttribute('job-id') || '';
  }

  set jobID(jobID: string) {
    this.setAttribute('job-id', jobID);
    this.reload();
  }

  get taskDriverUrl(): string {
    return getTaskDriverUrl(this);
  }

  set taskDriverUrl(url: string) {
    this.setAttribute('task-driver-url', url);
    if (this.job) {
      this._render();
      const graph = $$<TaskGraphSk>('task-graph-sk', this);
      graph?.draw([this.job]);
    }
  }

  get rpc(): TaskSchedulerService | null {
    return this._rpc;
  }

  set rpc(rpc: TaskSchedulerService | null) {
    this._rpc = rpc;
  }

  connectedCallback() {
    super.connectedCallback();
    this.rpc = GetTaskSchedulerService(this);
    this.reload();
  }

  private updateFrom(job: Job) {
    this.job = job;
    const start = new Date(this.job.createdAt!);
    const end =
      this.job.finishedAt && new Date(this.job.finishedAt).getTime() > 0
        ? new Date(this.job.finishedAt)
        : new Date(Date.now()); // Use Date.now so that it can be mocked.
    this.duration = diffDate(start.getTime(), end.getTime());
    const rs = this.job.repoState!;
    this.revisionLink = `${rs.repo}/+show/${rs.revision}`;
    if (rs.patch && rs.patch.issue !== '' && rs.patch.patchset !== '' && rs.patch.server !== '') {
      this.isTryJob = true;
      const p = rs.patch!;
      this.codereviewLink = `${p.server}/c/${p.issue}/${p.patchset}`;
    }
    [this.statusText, this.statusClass] = jobStatusToTextClass.get(this.job.status)!;

    // Identify failed tasks in the job.
    const failedTasks: FailedTask[] = [];
    this.job.tasks?.forEach((taskSummaries) => {
      taskSummaries.tasks?.forEach((task) => {
        if (
          task.status === TaskStatus.TASK_STATUS_FAILURE ||
          task.status === TaskStatus.TASK_STATUS_MISHAP
        ) {
          failedTasks.push({
            id: task.id!,
            name: taskSummaries.name,
          });
        }
      });
    });

    if (failedTasks.length > 0) {
      const summaryPromises = failedTasks.map((ft) =>
        fetch(`/json/task-summary/${ft.id}`)
          .then(jsonOrThrow)
          .then((s) => {
            ft.summary = s;
          })
          .catch(() => null)
      );

      Promise.all(summaryPromises).then(() => {
        this.failedTasks = failedTasks;
        this._render();
        const graph = $$<TaskGraphSk>('task-graph-sk', this);
        graph?.draw([this.job!]);
      });
    } else {
      this.failedTasks = [];
    }

    this._render();
    const graph = $$<TaskGraphSk>('task-graph-sk', this);
    graph?.draw([this.job]);
  }

  private reload() {
    if (!this.jobID || !this.rpc) {
      return;
    }
    this.rpc!.getJob({
      id: this.jobID,
    }).then((jobResp: GetJobResponse) => {
      this.updateFrom(jobResp.job!);
    });
  }

  private cancel() {
    if (!this.job) {
      return;
    }
    this.rpc
      ?.cancelJob({
        id: this.job.id,
      })
      .then((resp: CancelJobResponse) => {
        this.updateFrom(resp.job!);
      });
  }

  private searchByCodeReviewLink() {
    return (
      '/jobs/search' +
      '?server=' +
      encodeURIComponent(this.job!.repoState!.patch!.server) +
      '&issue=' +
      encodeURIComponent(this.job!.repoState!.patch!.issue) +
      '&patchset=' +
      encodeURIComponent(this.job!.repoState!.patch!.patchset)
    );
  }
}

define('job-sk', JobSk);
