import './index';
import { expect } from 'chai';
import fetchMock from 'fetch-mock';
import { TaskSk } from './task-sk';
import { setUpElementUnderTest } from '../../../infra-sk/modules/test_util';
import { FakeTaskSchedulerService, task0, task2 } from '../rpc-mock';
import { TaskStatus } from '../rpc';

describe('task-sk', () => {
  const newInstance = setUpElementUnderTest<TaskSk>('task-sk');

  let element: TaskSk;
  beforeEach(() => {
    element = newInstance();
  });

  afterEach(() => {
    fetchMock.restore();
  });

  it('does not fetch task summary for succeeded tasks', async () => {
    fetchMock.get(`/json/task-summary/${task0.id}`, {
      errorMessage: 'should not be fetched',
      analysis: 'should not be fetched',
    });
    element.rpc = new FakeTaskSchedulerService();
    element.taskID = task0.id;
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(element.textContent).to.include(task0.id);
    expect(fetchMock.called()).to.be.false;
    expect(element.textContent).to.not.include('Failed Task Summary');
  });

  it('fetches task summary for failed tasks', async () => {
    fetchMock.get(`/json/task-summary/${task2.id}`, {
      errorMessage: 'compile error',
      analysis: 'bad code',
    });
    element.rpc = new FakeTaskSchedulerService();
    element.taskID = task2.id;
    await fetchMock.flush(true);
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(fetchMock.called(`/json/task-summary/${task2.id}`)).to.be.true;
    expect(element.textContent).to.include('Failed Task Summary');
    expect(element.textContent).to.include('compile error');
  });

  it('fetches task summary for mishap tasks', async () => {
    fetchMock.get(`/json/task-summary/${task2.id}`, {
      errorMessage: 'bot died',
      analysis: 'infra mishap',
    });
    const rpc = new FakeTaskSchedulerService();
    const origGetTask = rpc.getTask.bind(rpc);
    rpc.getTask = (req) =>
      origGetTask(req).then((resp) => ({
        task: { ...resp.task!, status: TaskStatus.TASK_STATUS_MISHAP },
      }));
    element.rpc = rpc;
    element.taskID = task2.id;
    await fetchMock.flush(true);
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(fetchMock.called(`/json/task-summary/${task2.id}`)).to.be.true;
    expect(element.textContent).to.include('Failed Task Summary');
    expect(element.textContent).to.include('bot died');
  });

  it('propagates default, custom, and empty taskDriverUrl to task-graph-sk', async () => {
    element.rpc = new FakeTaskSchedulerService();
    element.taskID = task0.id;
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(element.querySelector('task-graph-sk a.task')!.getAttribute('href')).to.match(
      /^https:\/\/task-driver\.skia\.org\/td\//
    );

    element.taskDriverUrl = 'https://skia-task-driver.corp.goog/';
    expect(element.querySelector('task-graph-sk a.task')!.getAttribute('href')).to.match(
      /^https:\/\/skia-task-driver\.corp\.goog\/td\//
    );

    element.taskDriverUrl = '';
    expect(element.querySelector('task-graph-sk a.task')!.getAttribute('href')).to.match(
      /^https:\/\/chromium-swarm\.appspot\.com\/task\?id=/
    );
  });
});
