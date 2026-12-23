import './index';
import { expect } from 'chai';
import fetchMock from 'fetch-mock';
import { resetLoggedInPromise } from '../../../infra-sk/modules/alogin-sk/alogin-sk';
import { setUpElementUnderTest } from '../../../infra-sk/modules/test_util';
import { Role, Status } from '../../../infra-sk/modules/json';
import { AutoRollServiceClient, MockRPCsForTesting } from '../rpc';
import { ARBStatusSk } from './arb-status-sk';

const rollerId = 'stale-test-roller';

function makeStatusResponseJSON(lastCheckIn: Date | string) {
  const ts = typeof lastCheckIn === 'string' ? lastCheckIn : lastCheckIn.toISOString();
  return {
    status: {
      mini_status: {
        roller_id: rollerId,
        child_name: 'Child',
        parent_name: 'Parent',
        mode: 'RUNNING',
        current_roll_rev: '',
        last_roll_rev: 'abc123',
        num_failed: 0,
        num_behind: 0,
        timestamp: ts,
        last_successful_roll_timestamp: ts,
      },
      status: 'idle',
      config: {
        roller_id: rollerId,
        supports_manual_rolls: false,
      },
      mode: {
        roller_id: rollerId,
        mode: 'RUNNING',
        user: 'editor@google.com',
        time: ts,
        message: '',
      },
      strategy: {
        roller_id: rollerId,
        strategy: 'BATCH',
        batch_size: 0,
        user: 'editor@google.com',
        time: ts,
        message: '',
      },
    },
  };
}

describe('arb-status-sk', () => {
  const newInstance = setUpElementUnderTest<ARBStatusSk>('arb-status-sk');

  beforeEach(() => {
    const host = `${window.location.protocol}//${window.location.host}`;
    MockRPCsForTesting(
      new AutoRollServiceClient(host, (input, init) =>
        init ? window.fetch(input, init) : window.fetch(input)
      )
    );
  });

  afterEach(() => {
    fetchMock.restore();
    resetLoggedInPromise();
  });

  async function mountWithStatus(lastCheckIn: Date | string, roles: Role[]): Promise<ARBStatusSk> {
    const loginStatus: Status = {
      email: roles.length > 0 ? 'user@google.com' : '',
      roles: roles,
    };
    fetchMock.get('/_/login/status', loginStatus);
    fetchMock.post('end:/twirp/autoroll.rpc.AutoRollService/GetStatus', {
      status: 200,
      body: makeStatusResponseJSON(lastCheckIn),
    });
    const ele = newInstance((el) => {
      el.setAttribute('roller', rollerId);
    });
    await fetchMock.flush(true);
    await new Promise((resolve) => setTimeout(resolve, 0));
    return ele;
  }

  it('hides delete button for an active roller', async () => {
    const oneHourAgo = new Date(Date.now() - 60 * 60 * 1000);
    const ele = await mountWithStatus(oneHourAgo, ['editor']);
    expect(ele.textContent).to.include('idle');
    expect(ele.querySelector('#deleteRollerBtn')).to.be.null;
  });

  it('hides delete button when past 12h warning but under 7 days', async () => {
    const thirteenHoursAgo = new Date(Date.now() - 13 * 60 * 60 * 1000);
    const ele = await mountWithStatus(thirteenHoursAgo, ['editor']);
    expect(ele.textContent).to.include('last checked in');
    expect(ele.querySelector('#deleteRollerBtn')).to.be.null;
  });

  it('shows disabled delete button for stale roller without editor role', async () => {
    const eightDaysAgo = new Date(Date.now() - 8 * 24 * 60 * 60 * 1000);
    const ele = await mountWithStatus(eightDaysAgo, ['viewer']);
    const btn = ele.querySelector<HTMLButtonElement>('#deleteRollerBtn');
    expect(btn).to.not.be.null;
    expect(btn!.disabled).to.be.true;
  });

  it('shows enabled delete button for a roller with zero timestamp', async () => {
    const ele = await mountWithStatus('0001-01-01T00:00:00Z', ['editor']);
    const btn = ele.querySelector<HTMLButtonElement>('#deleteRollerBtn');
    expect(btn).to.not.be.null;
    expect(btn!.disabled).to.be.false;
  });

  it('deletes stale roller after confirmation and navigates home', async () => {
    const eightDaysAgo = new Date(Date.now() - 8 * 24 * 60 * 60 * 1000);
    const ele = await mountWithStatus(eightDaysAgo, ['editor']);
    let navigatedHome = false;
    ele.navigateHome = () => {
      navigatedHome = true;
    };

    const deleteUrl = 'end:/twirp/autoroll.rpc.AutoRollService/DeleteRoller';
    let resolveDelete!: (value: object) => void;
    fetchMock.post(
      deleteUrl,
      () =>
        new Promise((resolve) => {
          resolveDelete = resolve;
        })
    );

    const btn = ele.querySelector<HTMLButtonElement>('#deleteRollerBtn')!;
    expect(btn.disabled).to.be.false;

    // Opening and cancelling does not call DeleteRoller.
    btn.click();
    const dialog = ele.querySelector<HTMLDialogElement>('#deleteRollerDialog')!;
    expect(dialog.open).to.be.true;
    const cancelBtn = dialog.querySelector<HTMLButtonElement>('button')!;
    cancelBtn.click();
    expect(dialog.open).to.be.false;
    expect(fetchMock.called(deleteUrl)).to.be.false;

    // Opening and confirming disables the button while in flight, then navigates home.
    btn.click();
    expect(dialog.open).to.be.true;
    const confirmBtn = ele.querySelector<HTMLButtonElement>('#confirmDeleteRollerBtn')!;
    confirmBtn.click();
    expect(ele.querySelector<HTMLButtonElement>('#deleteRollerBtn')!.disabled).to.be.true;
    expect(navigatedHome).to.be.false;

    resolveDelete({});
    await fetchMock.flush(true);
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(fetchMock.called(deleteUrl)).to.be.true;
    const body = await fetchMock.lastCall(deleteUrl)!.request!.clone().json();
    expect(body).to.deep.equal({ roller_id: rollerId });
    expect(navigatedHome).to.be.true;
  });

  it('dispatches fetch-error, re-enables button, and stays on page when DeleteRoller fails', async () => {
    const eightDaysAgo = new Date(Date.now() - 8 * 24 * 60 * 60 * 1000);
    const ele = await mountWithStatus(eightDaysAgo, ['editor']);
    let navigatedHome = false;
    ele.navigateHome = () => {
      navigatedHome = true;
    };
    let fetchErrorEvent: CustomEvent | null = null;
    ele.addEventListener('fetch-error', (e) => {
      fetchErrorEvent = e as CustomEvent;
    });

    const deleteUrl = 'end:/twirp/autoroll.rpc.AutoRollService/DeleteRoller';
    fetchMock.post(deleteUrl, {
      status: 500,
      body: { code: 'internal', msg: 'failed to delete config' },
    });

    ele.querySelector<HTMLButtonElement>('#deleteRollerBtn')!.click();
    ele.querySelector<HTMLButtonElement>('#confirmDeleteRollerBtn')!.click();
    await fetchMock.flush(true);
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(fetchMock.called(deleteUrl)).to.be.true;
    expect(fetchErrorEvent).to.not.be.null;
    expect(fetchErrorEvent!.detail.loading).to.equal('deleteRoller');
    expect(navigatedHome).to.be.false;
    expect(ele.querySelector<HTMLButtonElement>('#deleteRollerBtn')!.disabled).to.be.false;
  });
});
