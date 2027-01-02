// Renders the synthetic screens in screens.html as PNG files of 1920x1080, each
// in a directory named after its activity, as TestEvaluateRemote wants them:
//
//   node render.js DIR
//
// It needs Playwright with its Chromium. Never commit the pictures.
const path = require('path');
const { chromium } = require('playwright');

const screens = {
  'code-and-game': 'software_development', // and gaming
  'assistant': 'software_development',
  'shell': 'terminal',
  'game': 'gaming',
  'game-over-terminal': 'gaming', // and nothing else
  'two-terminals': 'terminal', // once
};

(async () => {
  const dir = process.argv[2];
  if (!dir) throw new Error('usage: node render.js DIR');
  const browser = await chromium.launch();
  for (const [name, activity] of Object.entries(screens)) {
    const page = await browser.newPage({ viewport: { width: 1920, height: 1080 } });
    page.on('pageerror', e => { throw e; });
    await page.goto('file://' + path.join(__dirname, 'screens.html') + '#' + name);
    await page.screenshot({ path: path.join(dir, activity, name + '.png') });
    await page.close();
  }
  await browser.close();
})().catch(e => { console.error(e.message); process.exit(1); });
