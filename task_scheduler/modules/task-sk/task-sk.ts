/**
 * @module modules/task-sk
 * @description <h2><code>task-sk</code></h2>
 *
 * Displays basic information about a task, including a graph display of its
 * context within the job(s) which utilize it.
 *
 * @attr {string} taskID - Unique ID of the task to display.
 */
import { html } from 'lit/html.js';
import { diffDate } from '../../../infra-sk/modules/human';
import { define } from '../../../elements-sk/modules/define';
import { $$ } from '../../../infra-sk/modules/dom';
import { ElementSk } from '../../../infra-sk/modules/ElementSk';
import { jsonOrThrow } from '../../../infra-sk/modules/jsonOrThrow';
import {
  GetTaskSchedulerService,
  Job,
  Task,
  TaskSchedulerService,
  TaskStatus,
  GetTaskResponse,
  GetJobResponse,
} from '../rpc';
import { TaskGraphSk, getTaskDriverUrl } from '../task-graph-sk/task-graph-sk';
import '../task-graph-sk';
import '../../../infra-sk/modules/human-date-sk';
import { taskSummaryRows, TaskSummary } from '../../../infra-sk/modules/task-summary';

const taskStatusToTextColor = new Map<TaskStatus, [string, string]>();
taskStatusToTextColor.set(TaskStatus.TASK_STATUS_PENDING, ['pending', 'rgb(255, 255, 255)']);
taskStatusToTextColor.set(TaskStatus.TASK_STATUS_RUNNING, ['running', 'rgb(248, 230, 180)']);
taskStatusToTextColor.set(TaskStatus.TASK_STATUS_SUCCESS, ['succeeded', 'rgb(209, 228, 188)']);
taskStatusToTextColor.set(TaskStatus.TASK_STATUS_FAILURE, ['failed', 'rgb(217, 95, 2)']);
taskStatusToTextColor.set(TaskStatus.TASK_STATUS_MISHAP, ['mishap', 'rgb(117, 112, 179)']);

export class TaskSk extends ElementSk {
  private static template = (ele: TaskSk) => html`
    <div class="container">
      <h2>Task Information</h2>
      <table>
        <tr>
          <td>ID</td>
          <td>${ele.task!.id}</td>
        </tr>
        <tr>
          <td>Name</td>
          <td>${ele.task!.taskKey!.name}</td>
        </tr>
        <tr>
          <td>Status</td>
          <td style="background-color:${ele.statusColor}">${ele.statusText}</td>
        </tr>
        <tr>
          <td>Created</td>
          <td>
            <human-date-sk .date="${ele.task!.createdAt!}"></human-date-sk>
          </td>
        </tr>
        ${ele.task!.finishedAt && new Date(ele.task!.finishedAt).getTime() > 0
          ? html`
              <tr>
                <td>Finished</td>
                <td>
                  <human-date-sk .date="${ele.task!.finishedAt!}"></human-date-sk>
                </td>
              </tr>
            `
          : html``}
        <tr>
          <td>Duration</td>
          <td>${ele.duration}</td>
        </tr>
        <tr>
          <td>Repo</td>
          <td>
            <a href="${ele.task!.taskKey!.repoState!.repo}" target="_blank"
              >${ele.task!.taskKey!.repoState!.repo}</a
            >
          </td>
        </tr>
        <tr>
          <td>Revision</td>
          <td>
            <a href="${ele.revisionLink}" target="_blank"
              >${ele.task!.taskKey!.repoState!.revision}</a
            >
          </td>
        </tr>
        <tr>
          <td>Swarming Task</td>
          <td>
            <a href="${ele.swarmingTaskLink}" target="_blank">${ele.task!.swarmingTaskId}</a>
          </td>
        </tr>
        <tr>
          <td>Jobs</td>
          <td>${ele.jobs.map((job: Job) => html` <a href="/job/${job.id}">${job.name}</a> `)}</td>
        </tr>
        ${ele.isTryJob
          ? html`
              <tr>
                <td>Codereview Link</td>
                <td>
                  <a href="${ele.codereviewLink}" target="_blank">${ele.codereviewLink}</a>
                </td>
              </tr>
              <tr>
                <td>Codereview Server</td>
                <td>${ele.task!.taskKey!.repoState!.patch!.server}</td>
              </tr>
              <tr>
                <td>Issue</td>
                <td>${ele.task!.taskKey!.repoState!.patch!.issue}</td>
              </tr>
              <tr>
                <td>Patchset</td>
                <td>${ele.task!.taskKey!.repoState!.patch!.patchset}</td>
              </tr>
            `
          : html``}
      </table>
    </div>

    <div class="container">
      <h2>Context</h2>
      <task-graph-sk task-driver-url="${ele.taskDriverUrl}"></task-graph-sk>
    </div>

    ${ele.summary
      ? html`
          <div class="container">
            <h2>Failed Task Summary</h2>
            <table>
              ${taskSummaryRows(ele.summary)}
            </table>
          </div>
        `
      : html``}
  `;

  private codereviewLink: string = '';

  private duration: string = '';

  private isTryJob: boolean = false;

  private jobs: Job[] = [];

  private revisionLink: string = '';

  private _rpc: TaskSchedulerService | null = null;

  private statusColor: string = '';

  private statusText: string = '';

  private swarmingTaskLink: string = '';

  private task: Task | null = null;

  private summary: TaskSummary | null = null;

  constructor() {
    super(TaskSk.template);
  }

  get taskID(): string {
    return this.getAttribute('task-id') || '';
  }

  set taskID(taskID: string) {
    this.setAttribute('task-id', taskID);
    this.reload();
  }

  get swarming(): string {
    return this.getAttribute('swarming') || '';
  }

  set swarming(swarming: string) {
    this.setAttribute('swarming', swarming);
  }

  get taskDriverUrl(): string {
    return getTaskDriverUrl(this);
  }

  set taskDriverUrl(url: string) {
    this.setAttribute('task-driver-url', url);
    if (this.task) {
      this._render();
      const graph = $$<TaskGraphSk>('task-graph-sk', this);
      graph?.draw(this.jobs, this.task);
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

  private reload() {
    if (!this.taskID || !this.rpc) {
      return;
    }
    this.rpc!.getTask({
      id: this.taskID,
      includeStats: false,
    }).then((taskResp: GetTaskResponse) => {
      this.task = taskResp.task!;
      const start = new Date(this.task.createdAt!);
      const end =
        this.task.finishedAt && new Date(this.task.finishedAt).getTime() > 0
          ? new Date(this.task.finishedAt)
          : new Date(Date.now()); // Use Date.now so that it can be mocked.
      this.duration = diffDate(start.getTime(), end.getTime());
      const rs = this.task.taskKey!.repoState!;
      this.revisionLink = `${rs.repo}/+show/${rs.revision}`;
      if (rs.patch && rs.patch.issue !== '' && rs.patch.patchset !== '' && rs.patch.server !== '') {
        this.isTryJob = true;
        const p = rs.patch!;
        this.codereviewLink = `${p.server}/c/${p.issue}/${p.patchset}`;
      }
      [this.statusText, this.statusColor] = taskStatusToTextColor.get(this.task.status)!;
      this.swarmingTaskLink = `https://${this.task.taskExecutor}/task?id=${this.task.swarmingTaskId}`;
      const summaryPromise: Promise<TaskSummary | null> =
        this.task.status === TaskStatus.TASK_STATUS_FAILURE ||
        this.task.status === TaskStatus.TASK_STATUS_MISHAP
          ? fetch(`/json/task-summary/${this.task.id}`)
              .then(jsonOrThrow)
              .catch(() => null)
          : Promise.resolve(null);
      const jobReqs = this.task.jobs!.map((jobID: string) => this.rpc!.getJob({ id: jobID }));
      Promise.all([summaryPromise, Promise.all(jobReqs)]).then(
        ([summary, jobResps]: [TaskSummary | null, GetJobResponse[]]) => {
          this.summary = summary;
          this.jobs = jobResps
            .map((resp: GetJobResponse) => resp.job!)
            .sort((a: Job, b: Job) => (a.name < b.name ? -1 : 1));
          this._render();
          const graph = $$<TaskGraphSk>('task-graph-sk', this);
          graph?.draw(this.jobs, taskResp.task);
        }
      );
    });
  }
}

define('task-sk', TaskSk);
