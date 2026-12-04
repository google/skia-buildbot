import './index';
import { expect } from 'chai';
import { TaskGraphSk } from './task-graph-sk';

import { setUpElementUnderTest } from '../../../infra-sk/modules/test_util';
import { job1 } from '../rpc-mock';

describe('task-graph-sk', () => {
  const newInstance = setUpElementUnderTest<TaskGraphSk>('task-graph-sk');

  let element: TaskGraphSk;
  beforeEach(() => {
    element = newInstance();
  });

  it('renders job1', () => {
    element.draw([job1]);
    expect(element.getElementsByTagName('svg').length).to.equal(1);
    const taskLink = element.querySelector('a.task')!.getAttribute('href');
    expect(taskLink).to.match(/^https:\/\/task-driver\.skia\.org\/td\//);
  });

  it('uses custom taskDriverUrl', () => {
    element.taskDriverUrl = 'https://skia-task-driver.corp.goog';
    element.draw([job1]);
    const taskLink = element.querySelector('a.task')!.getAttribute('href');
    expect(taskLink).to.match(/^https:\/\/skia-task-driver\.corp\.goog\/td\//);
  });

  it('links directly to swarming when taskDriverUrl is empty', () => {
    element.taskDriverUrl = '';
    element.draw([job1]);
    const taskLink = element.querySelector('a.task')!.getAttribute('href');
    expect(taskLink).to.match(/^https:\/\/chromium-swarm\.appspot\.com\/task\?id=/);
  });
});
