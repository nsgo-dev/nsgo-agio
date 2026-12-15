// Retakes the READMEs' screenshots on macOS from Agio's demo build: the real
// app showing scripted tasks (cmd/agio/demo.go), so the images need no agent
// CLI. Each language and appearance gets its window. Run it from anywhere
// with `bun .github/screenshots/screenshots.mjs` after changing the app's
// look; it needs a screen and Go.
import { execFileSync, spawn } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

if (process.platform !== 'darwin') {
  console.error('The screenshots need macOS: they capture a native NSGo window.');
  process.exit(1);
}

const screens = path.dirname(fileURLToPath(import.meta.url));
const repo = path.resolve(screens, '..', '..');
const scratch = mkdtempSync(path.join(tmpdir(), 'agio-screenshots-'));
const binary = path.join(scratch, 'agio-demo');

// The color schemes shown, from cmd/agio/themes.go.
const schemes = { light: 'ocean', dark: 'ink' };

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function windowID() {
  try {
    return execFileSync('xcrun', ['swift', path.join(screens, 'window-id.swift'), 'agio-demo'], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'ignore'],
    }).trim();
  } catch {
    return '';
  }
}

// home writes a HOME of the demo's own, whose Agio settings choose the
// language and appearance and whose state sizes the window, so the user's
// own settings are neither read nor changed.
function home(lang, appearance) {
  const dir = path.join(scratch, 'home');
  rmSync(dir, { recursive: true, force: true });
  const agio = path.join(dir, 'Library', 'Application Support', 'Agio');
  mkdirSync(agio, { recursive: true });
  writeFileSync(
    path.join(agio, 'settings.yaml'),
    [
      `language: ${lang === 'zh' ? 'zh-Hans' : 'en'}`,
      `appearance: ${appearance}`,
      `light_scheme: ${schemes.light}`,
      `dark_scheme: ${schemes.dark}`,
      'stats_off: true',
      '',
    ].join('\n'),
  );
  writeFileSync(
    path.join(agio, 'state.yaml'),
    ['window:', '  width: 1180', '  height: 780', 'projects: [~/src/agio, ~/src/neorio, ~/src/nsgo]', ''].join('\n'),
  );
  return dir;
}

async function capture(lang, appearance) {
  const { AGIO_DEMO_DETAIL, AGIO_DEMO_NEW, ...inherited } = process.env;
  const env = { ...inherited, HOME: home(lang, appearance), AGIO_DEMO_LANG: lang };
  const output = path.join(screens, lang, `app-${appearance}.png`);
  const child = spawn(binary, { cwd: repo, env, stdio: 'ignore' });
  try {
    let id = '';
    for (let attempt = 0; attempt < 80 && !id; attempt++) {
      await sleep(100);
      if (child.exitCode !== null) throw new Error('The demo exited before its window opened.');
      id = windowID();
    }
    if (!id) throw new Error('The demo window did not appear.');
    execFileSync('osascript', ['-e', 'tell application "System Events" to set frontmost of process "agio-demo" to true']);
    await sleep(600);
    execFileSync('screencapture', ['-x', '-o', `-l${id}`, output], { stdio: 'inherit' });
    console.log(`wrote ${path.relative(repo, output)}`);
  } finally {
    child.kill('SIGTERM');
    await Promise.race([new Promise((resolve) => child.once('exit', resolve)), sleep(2000)]);
  }
}

try {
  console.log('Building the demo…');
  execFileSync('go', ['build', '-tags', 'agiodemo', '-o', binary, './cmd/agio'], { cwd: repo, stdio: 'inherit' });
  for (const lang of ['en', 'zh']) {
    for (const appearance of ['light', 'dark']) {
      await capture(lang, appearance);
    }
  }
} finally {
  rmSync(scratch, { recursive: true, force: true });
}
