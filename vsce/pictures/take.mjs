// Takes the pictures for the extension's store pages from the real extension in a real editor.
// The workflow "Extension pictures" (.github/workflows/extension-pictures.yaml) prepares the editor, KSail and
// two local clusters, and then runs this. It fails when a picture would not show what its name says.
// Take them again: gh workflow run extension-pictures.yaml, and when it is done, in this folder:
// gh run download <run> --name extension-pictures
import { _electron } from 'playwright';

const { EDITOR, EXTENSIONS, PROFILE, PROJECT, PICTURES } = process.env;

const app = await _electron.launch({
	executablePath: EDITOR,
	args: ['--no-sandbox', '--disable-gpu', '--force-device-scale-factor=2', '--password-store=basic', `--user-data-dir=${PROFILE}`, `--extensions-dir=${EXTENSIONS}`, '--skip-welcome', '--skip-release-notes', PROJECT],
	timeout: 90_000
});
try {
	const page = await app.firstWindow({ timeout: 90_000 });
	await page.waitForSelector('.monaco-workbench', { timeout: 90_000 });
	const wait = (ms) => page.waitForTimeout(ms);
	const shows = (selector, text) => page.locator(selector, { hasText: text }).first().waitFor({ timeout: 60_000 });
	const take = async (name) => {
		// Leave out the empty strip that the editor keeps for its title.
		const { width, height } = await page.evaluate(() => ({ width: innerWidth, height: innerHeight }));
		const top = Math.floor((await page.locator('.part.activitybar').boundingBox()).y);
		await page.screenshot({ path: `${PICTURES}/${name}.jpg`, quality: 80, type: 'jpeg', clip: { x: 0, y: top, width, height: height - top } });
	};
	const run = async (command) => {
		await page.keyboard.press('Control+Shift+P');
		await wait(1500);
		await page.keyboard.type(command, { delay: 30 });
		await shows('.quick-input-list .monaco-list-row', command);
		await page.keyboard.press('Enter');
	};
	const row = (text) => page.locator('.sidebar .monaco-list-row', { hasText: text }).first();

	await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0].setBounds({ x: 0, y: 0, width: 1100, height: 700 }));
	await wait(8000);
	for (let i = 0; i < 2; i++) {
		await page.keyboard.press('Escape');
		await wait(1000);
	}

	// 1. The clusters in the Kubernetes view, next to the file that describes one of them.
	await page.click('.activitybar [aria-label^="Kubernetes"]');
	await row(/k3d-blog.*KSail · Running/).waitFor({ timeout: 90_000 });
	await page.locator('.sidebar .pane-header', { hasText: 'Helm Repos' }).click();
	await wait(1000);
	await row(/^KSail$/).click();
	await row(/^shop.*Running/).waitFor({ timeout: 60_000 });
	await row('k3d-blog').locator('.monaco-tl-twistie').click();
	await row('Workloads').waitFor({ timeout: 60_000 });
	await page.keyboard.press('Control+P');
	await wait(1000);
	await page.keyboard.type('ksail.yaml', { delay: 30 });
	await wait(2000);
	await page.keyboard.press('Enter');
	await shows('.editor-instance', 'kind: Cluster');
	await wait(3000);
	await take('clusters');

	// 2. The choice of Kubernetes distribution for a new cluster.
	await run('KSail: Init Cluster');
	await shows('.quick-input-widget', '1/6');
	await page.keyboard.press('Enter');
	await shows('.quick-input-widget', '2/6');
	await page.keyboard.press('Enter');
	await shows('.quick-input-list .monaco-list-row', 'Talos');
	await wait(1500);
	await take('new-cluster');
	await page.keyboard.press('Escape');
	await wait(1000);

	// 3. What KSail says about a running cluster.
	await run('KSail: Show KSail Info');
	await wait(5000);
	await page.keyboard.press('Enter');
	await shows('.panel', 'Cert Manager');
	await run('View: Toggle Maximized Panel');
	await wait(2000);
	await page.click('.panel .view-lines');
	await page.keyboard.press('Control+Home');
	await shows('.panel', 'RUNNING');
	await wait(2000);
	await take('cluster-info');
} catch (error) {
	const page = await app.firstWindow();
	await page.screenshot({ path: `${PICTURES}/failed.jpg`, type: 'jpeg' });
	throw error;
} finally {
	await app.close();
}
