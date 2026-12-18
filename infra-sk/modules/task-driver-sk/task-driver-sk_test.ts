import './index';
import { expect } from 'chai';
import { TaskDriverSk } from './task-driver-sk';
import { taskDriverData } from './test_data';
import { setUpElementUnderTest } from '../test_util';

describe('task-driver-sk', () => {
  const newInstance = setUpElementUnderTest<TaskDriverSk>('task-driver-sk');

  const cloneData = () => JSON.parse(JSON.stringify(taskDriverData));

  let element: TaskDriverSk;
  beforeEach(() => {
    element = newInstance();
  });

  it('uses default taskSchedulerUrl and relative standalone launch link', () => {
    element.data = cloneData();
    const hrefs = Array.from(element.querySelectorAll('a')).map((a) => a.getAttribute('href'));
    expect(hrefs).to.include(`https://task-scheduler.skia.org/task/${taskDriverData.taskId}`);
    expect(hrefs).to.include(`/td/${taskDriverData.taskId}`);
  });

  it('uses custom taskSchedulerUrl and trims trailing slashes', () => {
    element.taskSchedulerUrl = 'https://skia-task-scheduler.corp.goog/';
    element.data = cloneData();
    const hrefs = Array.from(element.querySelectorAll('a')).map((a) => a.getAttribute('href'));
    expect(hrefs).to.include(`https://skia-task-scheduler.corp.goog/task/${taskDriverData.taskId}`);
  });

  it('updates taskSchedulerUrl link when set after data', () => {
    element.data = cloneData();
    element.taskSchedulerUrl = 'https://skia-task-scheduler.corp.goog';
    const hrefs = Array.from(element.querySelectorAll('a')).map((a) => a.getAttribute('href'));
    expect(hrefs).to.include(`https://skia-task-scheduler.corp.goog/task/${taskDriverData.taskId}`);
  });

  it('omits standalone launch link when embedded', () => {
    element.embedded = true;
    element.data = cloneData();
    const hrefs = Array.from(element.querySelectorAll('a')).map((a) => a.getAttribute('href'));
    expect(hrefs).to.not.include(`/td/${taskDriverData.taskId}`);
  });

  it('renders Louhi link and omits Task Scheduler link for Louhi runs', () => {
    const data = cloneData();
    data.taskId = 'louhi-exec-abc';
    data.properties = {
      local: false,
      louhiExecutionId: 'exec-abc',
      louhiProjectId: '6316342352543744',
      louhiFlowName: 'Build Foo',
    };
    element.data = data;
    const hrefs = Array.from(element.querySelectorAll('a')).map((a) => a.getAttribute('href'));
    expect(hrefs).to.not.include('https://task-scheduler.skia.org/task/louhi-exec-abc');
    expect(hrefs).to.include('https://louhi.corp.goog/6316342352543744/execution-detail/exec-abc');
    expect(element.textContent).to.include('Build Foo');
  });

  it('renders plain Louhi execution ID when louhiProjectId is omitted', () => {
    const data = cloneData();
    data.taskId = 'louhi-exec-abc';
    data.properties = {
      local: false,
      louhiExecutionId: 'exec-abc',
    };
    element.data = data;
    const hrefs = Array.from(element.querySelectorAll('a')).map((a) => a.getAttribute('href'));
    expect(hrefs).to.not.include('https://task-scheduler.skia.org/task/louhi-exec-abc');
    expect(hrefs.filter((h) => h && h.includes('louhi.corp.goog'))).to.have.length(0);
    expect(element.textContent).to.include('exec-abc');
  });
});
