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
});
