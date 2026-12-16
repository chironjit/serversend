import { beforeEach, describe, expect, it, vi } from 'vitest';
import { flushPromises, mount } from '@vue/test-utils';
import App from './App.vue';
import UiInput from './components/ui/UiInput.vue';

type Listener = (event: { data: unknown }) => void;
const bridge = vi.hoisted(() => ({
  listener: undefined as Listener | undefined,
  background: {
    Paused: vi.fn<() => Promise<boolean>>().mockResolvedValue(false),
    SetPaused: vi.fn<(paused: boolean) => Promise<void>>().mockResolvedValue(),
    LaunchAtLogin: vi.fn<() => Promise<boolean>>().mockResolvedValue(false),
    SetLaunchAtLogin: vi.fn<(enabled: boolean) => Promise<void>>().mockResolvedValue(),
    UpdatesEnabled: vi.fn<() => Promise<boolean>>().mockResolvedValue(true),
    CheckForUpdates: vi.fn<() => Promise<void>>().mockResolvedValue(),
    Quit: vi.fn<() => Promise<void>>().mockResolvedValue(),
  },
  service: {
    VaultUnlocked: vi.fn<() => Promise<boolean>>().mockResolvedValue(false),
    PrivateMode: vi.fn<() => Promise<boolean>>().mockResolvedValue(false),
    FilesPage: vi.fn<
      (
        parent: string,
        cursor: string,
      ) => Promise<{
        files: { id: string; name: string; directory?: boolean; linkTarget?: string }[];
        nextCursor: string;
        revision: string;
        snapshot: string;
      }>
    >(),
    CatalogChanged: vi.fn<(revision: string) => Promise<boolean>>(),
    Transfers: vi.fn<() => Promise<unknown[]>>(),
    CombinedTransfers: vi.fn<() => Promise<unknown[]>>(),
    CombinedBatches: vi.fn<() => Promise<unknown[]>>(),
    QueueActionScoped:
      vi.fn<(scope: string, id: number, batch: boolean, action: string) => Promise<void>>(),
    EditProfile: vi.fn<(origin: string, name: string, endpoints: string[]) => Promise<void>>(),
    QueueAction: vi.fn<(id: number, batch: boolean, action: string) => Promise<void>>(),
    QueueHealth: vi.fn<() => Promise<string>>().mockResolvedValue(''),
    SetBandwidth: vi.fn<(bytes: number) => Promise<void>>(),
    Bandwidth: vi.fn<() => Promise<number>>(),
    LogPath: vi.fn<() => Promise<string>>(),
    ShowLog: vi.fn<() => Promise<void>>(),
    ChooseAndRestore: vi.fn<(ids: string[], policy: string) => Promise<boolean>>(),
    Devices: vi.fn<(before: string) => Promise<unknown[]>>(),
    RevokeDevice: vi.fn<(id: string) => Promise<void>>(),
    ReplaceRecoveryCodes: vi.fn<(password: string, code: string) => Promise<string[]>>(),
    ChooseServerCA: vi.fn<(address: string) => Promise<unknown>>(),
    SessionStatus: vi.fn<() => Promise<{ next: string }>>(),
    CompleteReauthentication: vi.fn<(code: string) => Promise<unknown>>(),
    Profiles: vi.fn<() => Promise<unknown[]>>(),
    SetRemember: vi.fn<(remember: boolean) => Promise<void>>(),
    OpenProfile: vi.fn<(origin: string) => Promise<unknown>>(),
    RemoveProfile: vi.fn<(origin: string) => Promise<void>>(),
    Probe: vi.fn<(address: string) => Promise<unknown>>(),
    Approve: vi.fn<(fingerprint: string) => Promise<void>>(),
    SignIn: vi.fn<(username: string, password: string) => Promise<{ next: string }>>(),
    ReplacePassword: vi.fn<(password: string) => Promise<{ next: string }>>(),
    BeginEnrollment: vi.fn<() => Promise<{ secret: string; qr: string }>>(),
    ConfirmEnrollment: vi.fn<(code: string) => Promise<string[] | null>>(),
    CompleteSignIn: vi.fn<(code: string) => Promise<unknown>>(),
    SignOut: vi.fn<() => Promise<void>>(),
    SetPrivateMode: vi.fn<(value: boolean) => Promise<void>>(),
    Batches: vi.fn<() => Promise<unknown[] | null>>(),
    Files:
      vi.fn<
        (
          parent: string,
        ) => Promise<
          { id: string; name: string; directory?: boolean; linkTarget?: string }[] | null
        >
      >(),
    DeleteEntry: vi.fn<(id: string) => Promise<void>>(),
    CreateDirectory: vi.fn<(parent: string, name: string) => Promise<void>>(),
    TrashPage: vi.fn<(cursor: string) => Promise<unknown>>(),
    History: vi.fn<(id: string, cursor: string) => Promise<unknown>>(),
    ChooseAndUploadFolder: vi.fn<(parent: string) => Promise<void>>(),
    CancelTransfer: vi.fn<(id: number) => Promise<void>>(),
    CancelBatch: vi.fn<(id: number) => Promise<void>>(),
    ChooseAndUpload: vi.fn<() => Promise<number>>(),
    ChooseAndDownload: vi.fn<(id: string) => Promise<boolean>>(),
  },
}));
vi.mock('@wailsio/runtime', () => ({
  Events: {
    On: (_name: string, listener: Listener) => {
      bridge.listener = listener;
      return () => undefined;
    },
  },
}));
vi.mock('../bindings/github.com/chironjit/serversend/apps/desktop', () => ({
  TransferService: bridge.service,
  BackgroundService: bridge.background,
}));

const fingerprint = 'ab12'.repeat(16);

type Wrapper = ReturnType<typeof mount>;
const saved = {
  origin: 'https://saved.test:58443',
  username: 'alice',
  fingerprint,
  remember: true,
  vault_configured: true,
};
const session = {
  username: 'alice',
  origin: 'https://saved.test:58443',
  serverId: 's1',
  scope: 's1/a1',
};
const button = (wrapper: Wrapper, text: string) =>
  wrapper.findAll('button').find((b) => b.text() === text)!;
async function submit(wrapper: Wrapper, scope = '') {
  await wrapper.get(`${scope} form`.trim()).trigger('submit');
  await flushPromises();
}
async function goto(wrapper: Wrapper, tab: string) {
  await wrapper
    .get('nav[aria-label="Main"]')
    .findAll('button')
    .find((b) => b.text().startsWith(tab))!
    .trigger('click');
  await flushPromises();
}
// First run: no saved servers, so pairing fills the window.
async function onboard() {
  bridge.service.SignIn.mockResolvedValue({ next: 'second_factor' });
  bridge.service.CompleteSignIn.mockResolvedValue({ ...session, origin: 'https://server.test' });
  const wrapper = mount(App);
  await flushPromises();
  await submit(wrapper);
  await button(wrapper, 'They match — continue').trigger('click');
  await flushPromises();
  await submit(wrapper);
  await wrapper.get('form input').setValue('123456');
  await submit(wrapper);
  return wrapper;
}
// A saved, remembered server opens straight into the library.
async function mountLibrary() {
  bridge.service.Profiles.mockResolvedValue([saved]);
  bridge.service.OpenProfile.mockResolvedValue(session);
  const wrapper = mount(App);
  await flushPromises();
  return wrapper;
}

describe('desktop app', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    bridge.service.SessionStatus.mockResolvedValue({ next: 'files' });
    bridge.service.Profiles.mockResolvedValue([]);
    bridge.service.SetRemember.mockResolvedValue();
    bridge.service.SetPrivateMode.mockResolvedValue();
    localStorage.clear();
    delete document.documentElement.dataset.theme;
    bridge.service.Probe.mockResolvedValue({
      origin: 'https://server.test:58443',
      fingerprint,
      subject: 'CN=server',
      publicly_trusted: true,
    });
    bridge.service.Approve.mockResolvedValue();
    bridge.service.Batches.mockResolvedValue([]);
    bridge.service.FilesPage.mockImplementation(async (parent) => ({
      files: (await bridge.service.Files(parent)) ?? [],
      nextCursor: '',
      revision: '1',
      snapshot: 'snapshot',
    }));
    bridge.service.CatalogChanged.mockResolvedValue(false);
    bridge.service.Transfers.mockResolvedValue([]);
    bridge.service.Bandwidth.mockResolvedValue(0);
    bridge.service.SetBandwidth.mockResolvedValue();
    bridge.service.LogPath.mockResolvedValue('/config/ServerSend/serversend.log');
    bridge.service.ShowLog.mockResolvedValue();
    bridge.service.ChooseAndRestore.mockResolvedValue(true);
    bridge.service.QueueAction.mockImplementation(async (id, batch, action) => {
      if (action === 'cancel')
        await (batch ? bridge.service.CancelBatch(id) : bridge.service.CancelTransfer(id));
    });
    bridge.service.Files.mockResolvedValue([{ id: 'f1', name: 'report.txt' }]);
    bridge.service.ChooseAndUpload.mockResolvedValue(1);
    bridge.service.ChooseAndDownload.mockResolvedValue(true);
    bridge.service.SignOut.mockResolvedValue();
  });

  it('opens a saved server straight into the library without pairing or a password', async () => {
    const wrapper = await mountLibrary();
    expect(bridge.service.OpenProfile).toHaveBeenCalledWith('https://saved.test:58443');
    expect(bridge.service.SignIn).not.toHaveBeenCalled();
    expect(bridge.service.Approve).not.toHaveBeenCalled();
    expect(wrapper.text()).not.toContain('Connect to a server');
    expect(wrapper.text()).toContain('report.txt');
    expect(wrapper.get('nav[aria-label="Main"]').text()).toContain('Devices');
    wrapper.unmount();
  });

  it('reopens the last used server and asks for sign-in when it was not remembered', async () => {
    localStorage.setItem('serversend-last-server', 'https://second.test');
    bridge.service.Profiles.mockResolvedValue([
      saved,
      { origin: 'https://second.test', username: 'bob', vault_configured: true },
    ]);
    bridge.service.OpenProfile.mockResolvedValue({});
    const wrapper = mount(App);
    await flushPromises();
    expect(bridge.service.OpenProfile).toHaveBeenCalledWith('https://second.test');
    const dialog = wrapper.get('[role="dialog"]');
    expect(dialog.text()).toContain('Sign in');
    expect(dialog.get<HTMLInputElement>('input').element.value).toBe('bob');
    await button(wrapper, 'Cancel').trigger('click');
    await flushPromises();
    expect(wrapper.find('[role="dialog"]').exists()).toBe(false);
    wrapper.unmount();
  });

  it('asks once per server how files are stored before showing the browser', async () => {
    bridge.service.Profiles.mockResolvedValue([{ ...saved, vault_configured: false }]);
    bridge.service.OpenProfile.mockResolvedValue(session);
    const wrapper = mount(App);
    await flushPromises();
    expect(wrapper.text()).toContain('How should files be stored on this server?');
    expect(wrapper.text()).toContain('administrator who is signed in can technically open them');
    expect(bridge.service.FilesPage).not.toHaveBeenCalled();
    bridge.service.Profiles.mockResolvedValue([saved]);
    await submit(wrapper);
    expect(bridge.service.SetPrivateMode).toHaveBeenCalledWith(false);
    expect(wrapper.text()).toContain('report.txt');
    expect(wrapper.text()).toContain('Standard storage');
    wrapper.unmount();
  });

  it('lists this device and offline devices and confirms individual or other-device revocation', async () => {
    bridge.service.Devices.mockResolvedValue([
      { id: 'current', name: 'Current laptop', current: true, status: 'authorized' },
      { id: 'lost', name: 'Lost laptop', current: false, status: 'authorized' },
    ]);
    bridge.service.RevokeDevice.mockResolvedValue();
    const wrapper = await mountLibrary();
    await goto(wrapper, 'Devices');
    expect(wrapper.text()).toContain('Lost laptop');
    expect(wrapper.text()).toContain('This device');
    await button(wrapper, 'Revoke access').trigger('click');
    expect(bridge.service.RevokeDevice).not.toHaveBeenCalled();
    await button(wrapper, 'Confirm revocation').trigger('click');
    await flushPromises();
    expect(bridge.service.RevokeDevice).toHaveBeenCalledWith('lost');
    await button(wrapper, 'Sign out other devices').trigger('click');
    await button(wrapper, 'Confirm revocation').trigger('click');
    await flushPromises();
    expect(bridge.service.RevokeDevice).toHaveBeenCalledWith('others');
    bridge.service.RevokeDevice.mockRejectedValueOnce(
      new Error('Device access could not be revoked'),
    );
    await button(wrapper, 'Revoke access').trigger('click');
    await button(wrapper, 'Confirm revocation').trigger('click');
    await flushPromises();
    expect(wrapper.text()).toContain('Device access could not be revoked');
    bridge.service.ReplaceRecoveryCodes.mockResolvedValue(['RECOVERY-CODE']);
    await button(wrapper, 'Replace recovery codes').trigger('click');
    const form = wrapper.findAll('form').find((f) => f.text().includes('Generate new codes'))!;
    const [passwordInput, codeInput] = form.findAll('input');
    await passwordInput!.setValue('account password');
    await codeInput!.setValue('123456');
    await form.trigger('submit');
    await flushPromises();
    expect(bridge.service.ReplaceRecoveryCodes).toHaveBeenCalledWith('account password', '123456');
    expect(wrapper.text()).toContain('RECOVERY-CODE');
    await button(wrapper, 'I saved them').trigger('click');
    expect(wrapper.text()).not.toContain('RECOVERY-CODE');
    wrapper.unmount();
  });

  it('renews a remembered device with TOTP without asking for a password', async () => {
    bridge.service.Profiles.mockResolvedValue([saved]);
    bridge.service.OpenProfile.mockResolvedValue({ ...session, reauthenticationRequired: true });
    bridge.service.CompleteReauthentication.mockResolvedValue(session);
    const wrapper = mount(App);
    await flushPromises();
    expect(wrapper.text()).toContain('Verify this device');
    expect(wrapper.find('input[type="password"]').exists()).toBe(false);
    expect(bridge.service.FilesPage).not.toHaveBeenCalled();
    await wrapper.get('[role="dialog"] form input').setValue('123456');
    await submit(wrapper, '[role="dialog"]');
    expect(bridge.service.CompleteReauthentication).toHaveBeenCalledWith('123456');
    expect(bridge.service.SignIn).not.toHaveBeenCalled();
    expect(wrapper.text()).toContain('report.txt');
    wrapper.unmount();
  });

  it('onboards a new account through every mandatory step before showing files', async () => {
    const privateProbe = {
      origin: 'https://server.test:58443',
      fingerprint,
      subject: 'CN=server',
      publicly_trusted: false,
    };
    bridge.service.Probe.mockResolvedValue(privateProbe);
    bridge.service.ChooseServerCA.mockResolvedValue({
      ...privateProbe,
      authority_fingerprint: 'ca-fingerprint',
    });
    bridge.service.SignIn.mockResolvedValue({ next: 'replace_password' });
    bridge.service.ReplacePassword.mockResolvedValue({ next: 'enroll_totp' });
    bridge.service.BeginEnrollment.mockResolvedValue({
      secret: 'SECRETKEY',
      qr: 'data:image/png;base64,AA==',
    });
    bridge.service.ConfirmEnrollment.mockResolvedValue(['AAAA-1111', 'BBBB-2222']);
    bridge.service.CompleteSignIn.mockResolvedValue({
      username: 'admin',
      origin: 'https://server.test:58443',
      serverId: 's',
    });
    const wrapper = mount(App);
    await flushPromises();
    expect(wrapper.find('nav[aria-label="Main"]').exists()).toBe(false);
    await wrapper.find('form input').setValue('server.test:58443');
    await submit(wrapper);
    expect(wrapper.find('[data-test="fingerprint"]').text()).toBe(
      fingerprint.match(/.{4}/g)?.join(' '),
    );
    expect(wrapper.text()).toContain('private certificate');
    const approval = () => button(wrapper, 'They match — continue');
    expect(approval().attributes('disabled')).toBeDefined();
    await button(wrapper, 'Choose server CA certificate').trigger('click');
    await flushPromises();
    expect(bridge.service.ChooseServerCA).toHaveBeenCalledWith('https://server.test:58443');
    expect(wrapper.text()).toContain('ca-fingerprint');
    expect(bridge.service.Approve).not.toHaveBeenCalled();
    await approval().trigger('click');
    await flushPromises();
    expect(bridge.service.Approve).toHaveBeenCalledWith(fingerprint);
    const [user, pass] = wrapper.findAll('form input');
    await user?.setValue('admin');
    await pass?.setValue('temporary');
    await submit(wrapper);
    expect(wrapper.text()).toContain('Choose your password');
    await wrapper.find('form input').setValue('a long permanent password');
    await submit(wrapper);
    expect(wrapper.find('img').attributes('src')).toBe('data:image/png;base64,AA==');
    expect(wrapper.text()).toContain('SECRETKEY');
    await wrapper.find('form input').setValue('123456');
    await submit(wrapper);
    expect(wrapper.text()).toContain('AAAA-1111');
    expect(wrapper.text()).not.toContain('SECRETKEY');
    expect(bridge.service.Files).not.toHaveBeenCalled();
    await button(wrapper, 'I saved them — continue').trigger('click');
    await wrapper.find('form input').setValue('654321');
    await submit(wrapper);
    expect(bridge.service.CompleteSignIn).toHaveBeenCalledWith('654321');
    expect(wrapper.text()).toContain('report.txt');
    expect(wrapper.text()).not.toContain('AAAA-1111');
    wrapper.unmount();
  });

  it('keeps the user on the same step with the reason when an action fails', async () => {
    bridge.service.Probe.mockRejectedValue(new Error('could not reach a ServerSend server'));
    const wrapper = mount(App);
    await flushPromises();
    await wrapper.find('form input').setValue('nowhere.test');
    await submit(wrapper);
    expect(wrapper.find('[role="alert"]').text()).toContain('could not reach');
    expect(wrapper.text()).toContain('Connect to a server');
    expect(button(wrapper, 'Check server').attributes('disabled')).toBeUndefined();
    wrapper.unmount();
  });

  it('shows live transfer progress, a running indicator, failures and refreshed files', async () => {
    const wrapper = await onboard();
    await goto(wrapper, 'Transfers');
    expect(wrapper.text()).toContain('Files and folders you upload appear here.');
    const emit = (item: object) => bridge.listener?.({ data: [item] });
    const video = { id: 1, name: 'video.mp4', direction: 'upload', error: '', total: 1048576 };
    emit({ ...video, state: 'active', done: 524288 });
    await flushPromises();
    expect(wrapper.get('[aria-label="Files: Other files"] progress').attributes('value')).toBe(
      '50',
    );
    expect(wrapper.text()).toContain('512.0 KiB of 1.0 MiB');
    expect(wrapper.get('nav[aria-label="Main"]').find('[aria-label="1 running"]').exists()).toBe(
      true,
    );
    bridge.service.Files.mockResolvedValue([
      { id: 'f1', name: 'report.txt' },
      { id: 'f2', name: 'video.mp4' },
    ]);
    emit({ ...video, state: 'done', done: 1048576 });
    emit({
      id: 2,
      name: 'gone.bin',
      direction: 'download',
      state: 'failed',
      done: 0,
      total: 0,
      error: 'Sign in again to continue',
    });
    await flushPromises();
    expect(wrapper.find('[aria-label="Files: Other files"] progress').exists()).toBe(false);
    expect(wrapper.text()).toContain('Sign in again to continue');
    expect(wrapper.find('[aria-label$=" running"]').exists()).toBe(false);
    await goto(wrapper, 'Library');
    expect(wrapper.get('[aria-label="Files"]').text()).toContain('video.mp4');
    wrapper.unmount();
  });

  it('browses folders with breadcrumbs, one upload menu, and confirmed deletion', async () => {
    bridge.service.Files.mockResolvedValue([{ id: 'folder', name: 'Photos', directory: true }]);
    bridge.service.DeleteEntry.mockResolvedValue();
    bridge.service.ChooseAndUploadFolder.mockResolvedValue();
    const wrapper = await mountLibrary();
    bridge.service.Files.mockResolvedValue([{ id: 'file', name: 'image.jpg' }]);
    await wrapper
      .get('[aria-label="Files"]')
      .findAll('button')
      .find((b) => b.text() === 'Photos')!
      .trigger('click');
    await flushPromises();
    expect(bridge.service.Files).toHaveBeenLastCalledWith('folder');
    const crumbs = () => wrapper.get('[aria-label="Folder path"]');
    expect(crumbs().text()).toContain('Photos');
    await button(wrapper, 'Upload').trigger('click');
    expect(button(wrapper, 'Files…').exists()).toBe(true);
    await button(wrapper, 'Folder…').trigger('click');
    await flushPromises();
    expect(bridge.service.ChooseAndUploadFolder).toHaveBeenCalledWith('folder');
    const confirm = () => wrapper.find('[aria-label="Confirm deletion"]');
    await wrapper.get('[aria-label="Delete image.jpg"]').trigger('click');
    expect(bridge.service.DeleteEntry).not.toHaveBeenCalled();
    await confirm().findAll('button')[1]!.trigger('click');
    expect(confirm().exists()).toBe(false);
    await wrapper.get('[aria-label="Delete image.jpg"]').trigger('click');
    bridge.service.DeleteEntry.mockRejectedValueOnce(new Error('Wait for uploads'));
    await button(wrapper, 'Move to trash').trigger('click');
    await flushPromises();
    expect(wrapper.get('[role="alert"]').text()).toContain('Wait for uploads');
    expect(confirm().exists()).toBe(true);
    bridge.service.Files.mockResolvedValue([]);
    await button(wrapper, 'Move to trash').trigger('click');
    await flushPromises();
    expect(bridge.service.DeleteEntry).toHaveBeenLastCalledWith('file');
    expect(confirm().exists()).toBe(false);
    await crumbs().get('button').trigger('click');
    await flushPromises();
    expect(bridge.service.Files).toHaveBeenLastCalledWith('');
    expect(crumbs().text()).not.toContain('Photos');
    wrapper.unmount();
  });

  it('creates folders inline and replaces the listing with trash and versions', async () => {
    bridge.service.CreateDirectory.mockResolvedValue();
    bridge.service.TrashPage.mockResolvedValue({
      entries: [{ id: 't1', standard: { name: 'old.doc' } }],
    });
    bridge.service.History.mockResolvedValue({ versions: [] });
    const wrapper = await mountLibrary();
    await button(wrapper, 'New folder').trigger('click');
    await wrapper.get('[aria-label="New folder name"]').setValue('Taxes');
    await wrapper.get('form:has([aria-label="New folder name"])').trigger('submit');
    await flushPromises();
    expect(bridge.service.CreateDirectory).toHaveBeenCalledWith('', 'Taxes');
    expect(wrapper.find('[aria-label="New folder name"]').exists()).toBe(false);
    const versions = () => wrapper.findAll('button').find((b) => b.text() === 'Versions')!;
    expect(versions().attributes('disabled')).toBeDefined();
    await wrapper.get('[aria-label="Select report.txt"]').setValue(true);
    await versions().trigger('click');
    await flushPromises();
    expect(bridge.service.History).toHaveBeenCalledWith('f1', '');
    expect(wrapper.text()).toContain('Versions of report.txt');
    expect(wrapper.find('[aria-label="Files"]').exists()).toBe(false);
    await button(wrapper, 'Back to files').trigger('click');
    await button(wrapper, 'Trash').trigger('click');
    await flushPromises();
    expect(wrapper.text()).toContain('old.doc');
    expect(wrapper.find('[aria-label="Files"]').exists()).toBe(false);
    wrapper.unmount();
  });

  it('reports mixed and all-skipped selections with bounded, reviewable reasons', async () => {
    bridge.service.Batches.mockResolvedValue([
      {
        id: 1,
        name: 'Documents',
        state: 'done_with_skips',
        files: 2,
        completed: 2,
        failed: 0,
        directories: 3,
        skipped: 103,
        skippedItems: Array.from({ length: 100 }, (_, index) => ({
          path: `/Documents/link-${index}`,
          reason: 'Symbolic link; select the real target to upload it.',
        })),
        error: '',
        bytes: 3 * 1024 * 1024,
        startedAt: 1_000,
        finishedAt: 76_000,
      },
      {
        id: 2,
        name: 'shortcut',
        state: 'all_skipped',
        files: 0,
        completed: 0,
        failed: 0,
        directories: 0,
        skipped: 1,
        skippedItems: [
          { path: '/shortcut', reason: 'Symbolic link; select the real target to upload it.' },
        ],
        error: '',
      },
    ]);
    const wrapper = await onboard();
    await goto(wrapper, 'Transfers');
    const selections = wrapper.get('[aria-label="Uploads"]');
    expect(selections.text()).toContain('Completed with skipped items');
    expect(selections.text()).toContain('2 of 2 files · 103 skipped');
    expect(selections.text()).toContain('Zero files transferred. Every selected item was skipped.');
    expect(selections.text()).toContain('Showing 100 of 103 skipped paths');
    expect(selections.findAll('details')).toHaveLength(2);
    expect(selections.findAll('[aria-label="Skipped paths and reasons"] li')).toHaveLength(101);
    expect(selections.text()).toContain('/Documents/link-99');
    expect(selections.text()).toContain('took 1m 15s · 3.0 MiB · 41.0 KiB/s average');
    expect(selections.find('progress').exists()).toBe(false);
    wrapper.unmount();
  });

  it('summarises skipped items per selection instead of listing a row for each', async () => {
    bridge.service.Batches.mockResolvedValue([
      {
        id: 1,
        name: 'project',
        direction: 'upload',
        state: 'done_with_skips',
        files: 1252,
        completed: 1,
        failed: 0,
        directories: 3,
        skipped: 1251,
        skippedReasons: [
          { reason: 'Symbolic link or directory redirection skipped', count: 1250 },
          { reason: 'Unsupported special file skipped', count: 1 },
        ],
        skippedItems: [
          { path: '/project/node_modules/.bin/tsc', reason: 'Symbolic link skipped' },
          { path: '/project/run/socket', reason: 'Unsupported special file skipped' },
        ],
        error: '',
        finishedAt: 0,
      },
    ]);
    bridge.service.Transfers.mockResolvedValue([
      { id: 1, batchId: 1, name: 'main.ts', direction: 'upload', state: 'done', total: 10 },
      {
        id: 2,
        batchId: 1,
        name: 'tsc',
        direction: 'upload',
        state: 'skipped',
        error: 'Symbolic link',
      },
      {
        id: 3,
        batchId: 1,
        name: 'socket',
        direction: 'upload',
        state: 'skipped',
        error: 'Special',
      },
    ]);
    const wrapper = await onboard();
    await goto(wrapper, 'Transfers');
    const selections = wrapper.get('[aria-label="Uploads"]');
    const rows = selections.findAll('[aria-label="Files: project"] li');
    expect(rows).toHaveLength(1);
    expect(rows[0]!.text()).toContain('main.ts');
    expect(selections.text()).toContain('1 of 1252 files · 1251 skipped');
    expect(selections.text()).toContain('Review skipped items (1251)');
    const reasons = selections.findAll('[aria-label="Skipped items by reason"] li');
    expect(reasons).toHaveLength(2);
    expect(reasons[0]!.text()).toBe('1250 × Symbolic link or directory redirection skipped');
    expect(selections.text()).toContain('/project/node_modules/.bin/tsc');
    expect(selections.text()).toContain('Showing 2 of 1251 skipped paths');
    wrapper.unmount();
  });

  it('shows a stored symbolic link with its target and restores it as a link', async () => {
    bridge.service.Files.mockResolvedValue([
      { id: 'f1', name: 'report.txt', directory: false, linkTarget: '' },
      { id: 'l1', name: 'tsc', directory: false, linkTarget: '../typescript/bin/tsc' },
    ]);
    const wrapper = await onboard();
    const files = wrapper.get('[aria-label="Files"]');
    expect(files.text()).toContain('→ ../typescript/bin/tsc');
    expect(files.findAll('[title^="Symbolic link to"]')).toHaveLength(1);
    await wrapper.get('[aria-label="Download tsc"]').trigger('click');
    await flushPromises();
    expect(bridge.service.ChooseAndRestore).toHaveBeenLastCalledWith(['l1'], 'fail');
    expect(bridge.service.ChooseAndDownload).not.toHaveBeenCalled();
    wrapper.unmount();
  });

  it('refreshes selection outcomes after a failed scan and keeps failures distinct from skips', async () => {
    const wrapper = await onboard();
    bridge.service.Batches.mockResolvedValue([
      {
        id: 1,
        name: 'Unreadable folder',
        state: 'failed',
        files: 1,
        completed: 1,
        failed: 0,
        directories: 1,
        skipped: 1,
        skippedItems: [{ path: '/folder/link', reason: 'Symbolic link' }],
        error: 'Read directory: permission denied',
      },
    ]);
    bridge.service.ChooseAndUploadFolder.mockRejectedValueOnce(
      new Error('Read directory: permission denied'),
    );
    await button(wrapper, 'Upload').trigger('click');
    await button(wrapper, 'Folder…').trigger('click');
    await flushPromises();
    expect(wrapper.get('[role="alert"]').text()).toContain('Read directory: permission denied');
    expect(button(wrapper, 'Upload').attributes('disabled')).toBeUndefined();
    await goto(wrapper, 'Transfers');
    const selections = wrapper.get('[aria-label="Uploads"]');
    expect(selections.text()).toContain('Failed');
    expect(selections.text()).toContain('Read directory: permission denied');
    expect(selections.text()).not.toContain('Completed with skipped items');
    wrapper.unmount();
  });

  it('asks before uploading oversized private files unencrypted', async () => {
    bridge.service.Batches.mockResolvedValue([
      {
        id: 4,
        name: 'Private batch',
        state: 'done_with_skips',
        files: 2,
        completed: 0,
        failed: 0,
        directories: 0,
        skipped: 2,
        oversized: 2,
        skippedItems: [
          {
            id: 8,
            path: '/big/a.iso',
            reason: 'Larger than the 16 GiB private file limit',
            unencrypted: true,
          },
          {
            id: 9,
            path: '/big/b.iso',
            reason: 'Larger than the 16 GiB private file limit',
            unencrypted: true,
          },
        ],
        error: '',
      },
    ]);
    const wrapper = await onboard();
    await goto(wrapper, 'Transfers');
    const selections = () => wrapper.get('[aria-label="Uploads"]');
    expect(selections().text()).toContain('2 files are larger than the 16 GiB private file limit');
    await selections()
      .findAll('button')
      .find((b) => b.text() === 'Upload unencrypted…')!
      .trigger('click');
    expect(bridge.service.QueueAction).not.toHaveBeenCalledWith(4, true, 'unencrypted');
    expect(selections().text()).toContain('stored unencrypted on the server');
    await selections()
      .findAll('button')
      .find((b) => b.text() === 'Upload unencrypted')!
      .trigger('click');
    await flushPromises();
    expect(bridge.service.QueueAction).toHaveBeenLastCalledWith(4, true, 'unencrypted');
    await selections()
      .findAll('button')
      .filter((b) => b.text() === 'Keep skipped')[1]!
      .trigger('click');
    await flushPromises();
    expect(bridge.service.QueueAction).toHaveBeenLastCalledWith(8, false, 'keep_skipped');
    wrapper.unmount();
  });

  it('offers retry when upload summaries cannot be read', async () => {
    bridge.service.Batches.mockRejectedValueOnce(new Error('Summary unavailable'));
    const wrapper = await onboard();
    await goto(wrapper, 'Transfers');
    expect(wrapper.text()).toContain('Transfer summaries unavailable: Summary unavailable');
    await button(wrapper, 'Retry summaries').trigger('click');
    await flushPromises();
    expect(wrapper.text()).not.toContain('Transfer summaries unavailable');
    wrapper.unmount();
  });

  it('bounds finished transfer history while retaining current work', async () => {
    const wrapper = await onboard();
    await goto(wrapper, 'Transfers');
    const item = (id: number, state: string) => ({
      id,
      name: `${state}-${id}`,
      direction: 'upload',
      state,
      done: 1,
      total: 1,
      speed: 0,
      error: '',
    });
    bridge.service.Files.mockClear();
    // One batch per state, as a large folder scan and its uploads produce.
    bridge.listener?.({ data: [item(1, 'active')] });
    bridge.listener?.({ data: Array.from({ length: 501 }, (_, index) => item(index + 2, 'done')) });
    bridge.listener?.({
      data: Array.from({ length: 5000 }, (_, index) => item(index + 600, 'queued')),
    });
    bridge.listener?.({ data: [item(503, 'done')] });
    await flushPromises();
    const queue = wrapper.get('[aria-label="Files: Other files"]');
    expect(queue.findAll(':scope > li')).toHaveLength(200);
    expect(queue.text()).toContain('active-1');
    expect(queue.text()).toContain('queued-600');
    expect(queue.text()).not.toContain('queued-620');
    expect(queue.text()).toContain('done-503');
    expect(queue.text()).not.toContain('done-2');
    expect(wrapper.text()).toContain('File lists show up to 200 recent transfers');
    // Completed uploads refresh the listing at most once per interval.
    expect(bridge.service.Files).toHaveBeenCalledTimes(1);
    wrapper.unmount();
  });

  it('lists uploads newest first whatever order summaries arrive in', async () => {
    const batch = (id: number) => ({
      id,
      name: `selection-${id}`,
      direction: 'upload',
      state: 'done',
      files: 1,
      completed: 1,
      failed: 0,
      cancelled: 0,
      directories: 0,
      skipped: 0,
      skippedItems: [],
      error: '',
      bytes: 1,
      startedAt: 1,
      finishedAt: 2,
    });
    for (const order of [
      [1, 2, 3],
      [3, 2, 1],
    ]) {
      bridge.service.Batches.mockResolvedValue(order.map(batch));
      const wrapper = await onboard();
      await goto(wrapper, 'Transfers');
      const names = wrapper
        .get('[aria-label="Uploads started"]')
        .findAll(':scope > li')
        .map((li) => li.get('span.truncate').text());
      expect(names).toEqual(['selection-3', 'selection-2', 'selection-1']);
      wrapper.unmount();
    }
  });

  it('cancels running selections and individual transfers', async () => {
    bridge.service.CancelTransfer.mockResolvedValue();
    bridge.service.CancelBatch.mockResolvedValue();
    bridge.service.Batches.mockResolvedValue([
      {
        id: 7,
        name: 'Photos',
        state: 'running',
        files: 3,
        completed: 1,
        failed: 0,
        cancelled: 1,
        directories: 1,
        skipped: 0,
        skippedItems: [],
        error: '',
        bytes: 1,
        startedAt: 1,
        finishedAt: 0,
      },
    ]);
    const wrapper = await onboard();
    await goto(wrapper, 'Transfers');
    const queued = {
      id: 3,
      name: 'a.jpg',
      direction: 'upload',
      state: 'queued',
      done: 0,
      total: 1,
      error: '',
    };
    bridge.listener?.({
      data: [
        queued,
        { id: 4, name: 'b.jpg', direction: 'upload', state: 'done', done: 1, total: 1, error: '' },
      ],
    });
    await flushPromises();
    const selections = wrapper.get('[aria-label="Uploads"]');
    expect(selections.text()).toContain('1 cancelled');
    expect(selections.find('progress').attributes('value')).toBe('33');
    await selections.get('[aria-label="Cancel Photos"]').trigger('click');
    expect(bridge.service.QueueAction).toHaveBeenCalledWith(7, true, 'cancel');
    await flushPromises();
    bridge.listener?.({ data: [queued] });
    await flushPromises();
    const queue = wrapper.get('[aria-label="Files: Other files"]');
    expect(queue.find('[aria-label="Cancel b.jpg"]').exists()).toBe(false);
    await queue.get('[aria-label="Cancel a.jpg"]').trigger('click');
    expect(bridge.service.QueueAction).toHaveBeenCalledWith(3, false, 'cancel');
    wrapper.unmount();
  });

  it('keeps catalog rows and selections bounded to one page and navigates both directions', async () => {
    bridge.service.FilesPage.mockImplementation(async (_parent, cursor) => ({
      files: Array.from({ length: 100 }, (_, index) => ({
        id: String(index + (cursor ? 100 : 0)),
        name: `file-${index + (cursor ? 100 : 0)}`,
      })),
      nextCursor: cursor ? '' : 'next-page',
      revision: '7',
      snapshot: 'snapshot-7',
    }));
    const wrapper = await mountLibrary();
    expect(wrapper.get('[aria-label="Files"]').findAll(':scope > li')).toHaveLength(101);
    await wrapper.get('[aria-label="Select file-0"]').setValue(true);
    expect(wrapper.get('[aria-label="Restore selection"]').text()).toContain('1 selected');
    await button(wrapper, 'Next').trigger('click');
    await flushPromises();
    expect(bridge.service.FilesPage).toHaveBeenLastCalledWith('', 'next-page');
    expect(wrapper.get('[aria-label="Files"]').text()).toContain('file-100');
    expect(wrapper.get('[aria-label="Files"]').text()).not.toContain('file-0');
    expect(wrapper.find('[aria-label="Restore selection"]').exists()).toBe(false);
    expect(wrapper.text()).toContain('Page 2');
    await button(wrapper, 'Previous').trigger('click');
    await flushPromises();
    expect(bridge.service.FilesPage).toHaveBeenLastCalledWith('', '');
    expect(wrapper.text()).toContain('Page 1');
    wrapper.unmount();
  });

  it('discards an expired continuation and clears selections before showing the refreshed first page', async () => {
    let refreshed = false;
    bridge.service.FilesPage.mockImplementation(async (_parent, cursor) => {
      if (cursor) {
        refreshed = true;
        throw new Error('snapshot_expired: catalog changed');
      }
      return {
        files: [{ id: refreshed ? 'new' : 'old', name: refreshed ? 'new.txt' : 'old.txt' }],
        nextCursor: refreshed ? '' : 'expired',
        revision: refreshed ? '2' : '1',
        snapshot: 's',
      };
    });
    const wrapper = await mountLibrary();
    await wrapper.get('[aria-label="Select old.txt"]').setValue(true);
    await button(wrapper, 'Next').trigger('click');
    await flushPromises();
    expect(wrapper.text()).toContain('The folder changed or its page expired');
    expect(wrapper.get('[aria-label="Files"]').text()).toContain('new.txt');
    expect(wrapper.get('[aria-label="Files"]').text()).not.toContain('old.txt');
    expect(wrapper.find('[aria-label="Restore selection"]').exists()).toBe(false);
    expect(wrapper.find('[aria-label="File pages"]').exists()).toBe(false);
    wrapper.unmount();
  });

  it('reconciles catalog revisions after reconnect without replacing an unchanged current page', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    let wrapper: Wrapper | undefined;
    try {
      wrapper = await mountLibrary();
      bridge.service.FilesPage.mockClear();
      await vi.advanceTimersByTimeAsync(30000);
      expect(bridge.service.CatalogChanged).toHaveBeenLastCalledWith('1');
      expect(bridge.service.FilesPage).not.toHaveBeenCalled();
      bridge.service.CatalogChanged.mockResolvedValue(true);
      bridge.service.FilesPage.mockResolvedValue({
        files: [{ id: 'new', name: 'after-reconnect.txt' }],
        nextCursor: '',
        revision: '2',
        snapshot: 'new-snapshot',
      });
      await vi.advanceTimersByTimeAsync(30000);
      expect(bridge.service.FilesPage).toHaveBeenLastCalledWith('', '');
      expect(wrapper.get('[aria-label="Files"]').text()).toContain('after-reconnect.txt');
      expect(wrapper.text()).toContain('The folder changed. Showing the latest first page.');
    } finally {
      wrapper?.unmount();
      vi.useRealTimers();
    }
  });

  it('asks for a full sign-in when the device authorization is revoked', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    let wrapper: Wrapper | undefined;
    try {
      wrapper = await mountLibrary();
      bridge.service.SessionStatus.mockResolvedValue({ next: 'password' });
      await vi.advanceTimersByTimeAsync(30000);
      const dialog = wrapper.get('[role="dialog"]');
      expect(dialog.text()).toContain('Device authorization expired or was revoked');
      expect(wrapper.find('[aria-label="Files"]').exists()).toBe(false);
    } finally {
      wrapper?.unmount();
      vi.useRealTimers();
    }
  });

  it('restores selected files and folders with an explicit existing-file policy', async () => {
    bridge.service.Files.mockResolvedValue([
      { id: 'folder', name: 'Photos', directory: true },
      { id: 'file', name: 'report.txt' },
    ]);
    const wrapper = await mountLibrary();
    await wrapper.get('[aria-label="Select Photos"]').setValue(true);
    await wrapper.get('[aria-label="Select report.txt"]').setValue(true);
    await button(wrapper, 'Download 2…').trigger('click');
    await flushPromises();
    expect(bridge.service.ChooseAndRestore).toHaveBeenLastCalledWith(['folder', 'file'], 'fail');
    await wrapper.get('[aria-label="Existing file policy"]').setValue('replace');
    await button(wrapper, 'Download 2…').trigger('click');
    await flushPromises();
    expect(bridge.service.ChooseAndRestore).toHaveBeenLastCalledWith(['folder', 'file'], 'replace');
    await wrapper.get('[aria-label="Existing file policy"]').setValue('skip');
    await wrapper.get('[aria-label="Download Photos"]').trigger('click');
    await flushPromises();
    expect(bridge.service.ChooseAndRestore).toHaveBeenLastCalledWith(['folder'], 'skip');
    bridge.service.ChooseAndRestore.mockRejectedValueOnce(new Error('Destination is not writable'));
    await wrapper.get('[aria-label="Download Photos"]').trigger('click');
    await flushPromises();
    expect(wrapper.get('[role="alert"]').text()).toContain('Destination is not writable');
    expect(wrapper.get('[aria-label="Download Photos"]').attributes('disabled')).toBeUndefined();
    wrapper.unmount();
  });

  it('loads durable wait states and offers pause, resume, retry and persisted bandwidth controls', async () => {
    bridge.service.Bandwidth.mockResolvedValue(1572864);
    bridge.service.Batches.mockResolvedValue([
      {
        id: 7,
        name: 'Documents',
        state: 'running',
        files: 3,
        completed: 0,
        directories: 0,
        skipped: 0,
        failed: 0,
        error: '',
      },
    ]);
    bridge.service.Transfers.mockResolvedValue([
      {
        id: 1,
        name: 'paused.txt',
        direction: 'upload',
        state: 'paused',
        done: 1,
        total: 2,
        error: '',
      },
      {
        id: 2,
        name: 'offline.txt',
        direction: 'download',
        state: 'waiting_network',
        done: 1,
        total: 2,
        error: 'Connection unavailable',
      },
      {
        id: 3,
        name: 'failed.txt',
        direction: 'upload',
        state: 'failed',
        done: 0,
        total: 2,
        error: 'Source missing',
      },
    ]);
    const wrapper = await mountLibrary();
    await goto(wrapper, 'Transfers');
    expect(wrapper.text()).toContain('Waiting for connection');
    expect(wrapper.text()).toContain('Connection unavailable');
    expect(wrapper.get('[aria-label="Downloads"]').text()).toContain('offline.txt');
    expect(wrapper.get('[aria-label="Uploads"]').text()).not.toContain('offline.txt');
    await wrapper.get('[aria-label="Pause Documents"]').trigger('click');
    await flushPromises();
    expect(bridge.service.QueueAction).toHaveBeenLastCalledWith(7, true, 'pause');
    await wrapper.get('[aria-label="Resume paused.txt"]').trigger('click');
    await flushPromises();
    expect(bridge.service.QueueAction).toHaveBeenLastCalledWith(1, false, 'resume');
    await wrapper.get('[aria-label="Retry failed.txt"]').trigger('click');
    await flushPromises();
    expect(bridge.service.QueueAction).toHaveBeenLastCalledWith(3, false, 'retry');
    bridge.background.Paused.mockResolvedValueOnce(true);
    await button(wrapper, 'Pause all transfers').trigger('click');
    await flushPromises();
    expect(bridge.background.SetPaused).toHaveBeenLastCalledWith(true);
    await button(wrapper, 'Resume all transfers').trigger('click');
    await flushPromises();
    expect(bridge.background.SetPaused).toHaveBeenLastCalledWith(false);
    await wrapper.get('header [aria-label="Check for updates"]').trigger('click');
    expect(bridge.background.CheckForUpdates).toHaveBeenCalled();
    await goto(wrapper, 'Settings');
    expect((wrapper.get('#bandwidth').element as HTMLInputElement).value).toBe('1.5');
    await wrapper.get('#bandwidth').setValue('2.25');
    expect(
      wrapper
        .findAllComponents(UiInput)
        .find((input) => input.attributes('id') === 'bandwidth')
        ?.props(),
    ).toMatchObject({ modelValue: '2.25' });
    await wrapper
      .findAll('form')
      .find((form) => form.find('#bandwidth').exists())!
      .trigger('submit');
    await flushPromises();
    expect(bridge.service.SetBandwidth).toHaveBeenLastCalledWith(2359296);
    const toggle = (text: string) =>
      wrapper
        .findAll('label')
        .find((label) => label.text() === text)!
        .get('input');
    bridge.background.SetLaunchAtLogin.mockRejectedValueOnce(new Error('Autostart unavailable'));
    await toggle('Launch at login in the tray').setValue(true);
    await flushPromises();
    expect(wrapper.get('[role="alert"]').text()).toContain('Autostart unavailable');
    expect((toggle('Launch at login in the tray').element as HTMLInputElement).checked).toBe(false);
    await wrapper
      .findAll('button')
      .find((button) => button.text() === 'Quit ServerSend')!
      .trigger('click');
    expect(bridge.background.Quit).toHaveBeenCalled();
    const diagnostics = wrapper.get('[aria-label="Diagnostics"]');
    expect(diagnostics.text()).toContain('/config/ServerSend/serversend.log');
    bridge.service.ShowLog.mockRejectedValueOnce(new Error('No file manager'));
    await button(wrapper, 'Show log file').trigger('click');
    await flushPromises();
    expect(diagnostics.get('[role="alert"]').text()).toContain('No file manager');
    await button(wrapper, 'Show log file').trigger('click');
    await flushPromises();
    expect(bridge.service.ShowLog).toHaveBeenCalledTimes(2);
    expect(diagnostics.find('[role="alert"]').exists()).toBe(false);
    await goto(wrapper, 'Transfers');
    bridge.service.QueueAction.mockRejectedValueOnce(new Error('Queue update failed'));
    await wrapper.get('[aria-label="Resume paused.txt"]').trigger('click');
    await flushPromises();
    expect(wrapper.get('[role="alert"]').text()).toContain('Queue update failed');
    wrapper.unmount();
  });

  it('applies and persists the chosen theme', async () => {
    const wrapper = mount(App);
    await flushPromises();
    expect(document.documentElement.dataset.theme).toBeUndefined();
    await wrapper.find('input[value="dark"]').setValue(true);
    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(localStorage.getItem('serversend-theme')).toBe('dark');
    wrapper.unmount();
    mount(App);
    expect(document.documentElement.dataset.theme).toBe('dark');
  });

  it('discards buffered transfer events from another account', async () => {
    const wrapper = await mountLibrary();
    await goto(wrapper, 'Transfers');
    const event = { direction: 'upload', state: 'active', done: 1, total: 2, error: '' };
    bridge.listener?.({
      data: [
        { ...event, id: 900, scope: 'old-server/old-account', name: 'old-private-name' },
        { ...event, id: 901, scope: 's1/a1', name: 'current-file' },
      ],
    });
    await flushPromises();
    expect(wrapper.text()).not.toContain('old-private-name');
    expect(wrapper.text()).toContain('current-file');
    wrapper.unmount();
  });

  it('saves approved routes and requires explicit trust repair confirmation', async () => {
    bridge.service.Profiles.mockResolvedValue([
      { origin: 'https://saved.test:58443', name: 'Home', endpoints: [], vault_configured: true },
    ]);
    bridge.service.OpenProfile.mockResolvedValue({});
    bridge.service.EditProfile.mockResolvedValue();
    bridge.service.RemoveProfile.mockResolvedValue();
    const wrapper = mount(App);
    await flushPromises();
    await button(wrapper, 'Cancel').trigger('click');
    await goto(wrapper, 'Servers');
    await button(wrapper, 'Edit').trigger('click');
    await wrapper.get('textarea').setValue('https://127.0.0.2:58443');
    await wrapper.get('[aria-label="Edit server profile"]').trigger('submit');
    await flushPromises();
    expect(bridge.service.EditProfile).toHaveBeenCalledWith('https://saved.test:58443', 'Home', [
      'https://127.0.0.2:58443',
    ]);
    await button(wrapper, 'Repair trust').trigger('click');
    expect(bridge.service.RemoveProfile).not.toHaveBeenCalled();
    await button(wrapper, 'Forget trust and pair again').trigger('click');
    await flushPromises();
    expect(bridge.service.RemoveProfile).toHaveBeenCalledWith('https://saved.test:58443');
    expect(wrapper.get('[role="dialog"]').text()).toContain('Check server');
    expect(wrapper.get<HTMLInputElement>('[role="dialog"] input').element.value).toBe(
      'https://saved.test:58443',
    );
    wrapper.unmount();
  });

  it('shows combined queues and sends controls with their original scope', async () => {
    const wrapper = await mountLibrary();
    await goto(wrapper, 'Transfers');
    bridge.service.CombinedBatches.mockResolvedValue([]);
    bridge.service.CombinedTransfers.mockResolvedValue([
      {
        id: 55,
        scope: 's2/a1',
        name: 'other-server-file',
        direction: 'upload',
        state: 'paused',
        done: 0,
        total: 12,
        error: '',
      },
    ]);
    const combined = async (value: boolean) => {
      await goto(wrapper, 'Settings');
      await wrapper
        .findAll('label')
        .find((l) => l.text().includes('Show all signed-in servers'))!
        .get('input')
        .setValue(value);
      await goto(wrapper, 'Transfers');
    };
    await combined(true);
    expect(wrapper.text()).toContain('other-server-file');
    await wrapper.get('[aria-label="Resume other-server-file"]').trigger('click');
    await flushPromises();
    expect(bridge.service.QueueActionScoped).toHaveBeenCalledWith('s2/a1', 55, false, 'resume');
    await combined(false);
    expect(wrapper.text()).not.toContain('other-server-file');
    wrapper.unmount();
  });
});
