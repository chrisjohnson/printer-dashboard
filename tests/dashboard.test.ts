import { test, expect, type Page } from '@playwright/test';

// A minimal, fully synthetic printer shared by the ordering and transport
// describes at the bottom of this file. Declared at module scope because three
// describes use it ('List order', 'Transport badge', 'List order — error
// kinds'); it used to live inside 'List order', where the other two could not
// see it and threw `ReferenceError: base is not defined` on every run.
const base = {
  type: 'snapmaker',
  online: true,
  progress: 0.5,
  remaining_time: 0,
  elapsed_time: 0,
  current_file: '',
  current_layer: 0,
  total_layers: 0,
  bed_temp: 20,
  bed_target_temp: null,
  nozzle_temp: 20,
  nozzle_target_temp: null,
  chamber_temp: null,
  chamber_target_temp: null,
  has_chamber: false,
  hms_errors: [],
  hms_warnings: [],
};

// Silences the page's own status socket for a spec that drives the frontend by
// hand (mergeWithCache()/updateCard()).
//
// The specs used to do this with `page.route('**/ws', abort)`, which has never
// worked: Playwright does not intercept WebSocket handshakes, so the socket
// connected anyway and the real drivers kept pushing over it (the stub U1 polls
// every 3s and broadcasts each poll). Replacing the constructor before any page
// script runs is the only thing that actually stops it — and it also keeps the
// socket's reconnect path from firing loadPrinters() again mid-test, which
// replaces #printer-list wholesale and wipes a synthetic card a test has just
// injected.
const silenceWebSocket = (page: Page) =>
  page.addInitScript(() => {
    (window as any).WebSocket = function StubWebSocket() {
      this.onopen = null;
      this.onmessage = null;
      this.onclose = null;
      this.onerror = null;
      this.readyState = 0;
      this.close = function () {};
      this.send = function () {};
    } as any;
  });

// Resolves once the page's own initial loadPrinters() has landed.
//
// loadPrinters() replaces #printer-list's contents wholesale, so a card a test
// injects before it finishes is gone a moment later, and a test that reads the
// card list before it runs sees the pre-load skeleton cards (which have no id
// at all). The cache is populated and the cards rendered in one synchronous
// block, so a non-empty cache means "the real cards are in the DOM"; the
// _camerasRendered check is the belt to that braces — the camera state is what
// decides whether a card gets a camera block at all, and it used to land on a
// second loadPrinters() pass (see applyCamerasState's aboutToRender).
const waitForFleet = async (page: Page) => {
  await page.waitForFunction(() => {
    const w = window as any;
    return (
      Object.keys(w._printerCache || {}).length > 0 &&
      w._camerasRendered === w._camerasServer
    );
  });
};

// Injects the given printers as real cards, in the order given, then lets the
// client's own sort place each one and returns the resulting card ids.
//
// The cards are inserted worst-first on purpose, so an order that comes out
// right can only have come from the sort and not from insertion order.
// `container.innerHTML = ''` first drops the stub fleet, so the assertion is
// about exactly these cards.
const sortViaReorderCard = async (
  page: Page,
  printers: Array<Record<string, unknown> & { id: string }>,
): Promise<string[]> => {
  await silenceWebSocket(page);
  await page.goto('/');
  await waitForFleet(page);
  return page.evaluate((list) => {
    const w = window as any;
    const container = document.getElementById('printer-list');
    container.innerHTML = '';
    for (const p of list) {
      w._printerCache[p.id] = p;
      container.insertAdjacentHTML('beforeend', w.renderCard(p));
    }
    for (const p of list) w.reorderCard(p.id);
    return Array.from(container.querySelectorAll('.card')).map((c) => c.id);
  }, printers);
};

test.describe('Dashboard', () => {
  test('page title is Printer Dashboard', async ({ page }) => {
    await page.goto('/');
    await expect(page).toHaveTitle('Printer Dashboard');
  });

  test('shows printer count and add printer button', async ({ page }) => {
    await page.goto('/');
    await expect(page.locator('h1')).toContainText('Printer Dashboard');
    // Should show printer count when printers exist
    await expect(page.locator('#printer-count')).not.toBeEmpty();
    // Add Printer button should be visible
    await expect(page.locator('a.add-printer')).toContainText('+ Add Printer');
  });

  test('shows printer cards for all printers', async ({ page }) => {
    await page.goto('/');
    // Check that printer cards are rendered — should show Bambu + Snapmaker printers
    const cards = page.locator('.card');
    const count = await cards.count();
    expect(count).toBeGreaterThanOrEqual(1);
  });

  test('onboarding page loads and shows printer type selection', async ({
    page,
  }) => {
    await page.goto('/onboarding');
    await expect(page.locator('h1')).toContainText('+ Add Printer');
    await expect(page.locator('p.subtitle')).toHaveText(
      'Select your printer type to get started.',
    );
  });

  test('server has health endpoint', async ({ page }) => {
    const response = await page.request.get('/api/health');
    expect(response.status()).toBe(200);
    const body = await response.json();
    expect(body).toHaveProperty('status', 'ok');
  });

  test('api returns printers with camera streams', async ({ page }) => {
    const response = await page.request.get('/api/printers');
    expect(response.status()).toBe(200);
    const body = await response.json();
    expect(body).toHaveProperty('printers');
    expect(body.printers.length).toBeGreaterThanOrEqual(1);

    // Check that snapmaker printers have camera streams (screen/snapshot + touchscreen)
    const snapmakerPrinters = body.printers.filter(
      (p: any) => p.type === 'snapmaker',
    );
    for (const p of snapmakerPrinters) {
      expect(p.camera_streams).toBeDefined();
      expect(p.camera_streams.length).toBeGreaterThanOrEqual(1);
      // Touchscreen streams are NOT proxied — they are raw printer URLs
      const touchscreen = p.camera_streams.find(
        (c: any) => c.type === 'touchscreen',
      );
      if (touchscreen) {
        expect(touchscreen.url).toContain('/screen/snapshot');
        expect(touchscreen.url).not.toContain('/api/camera/proxy');
      }
      // Internal streams should be proxied
      const internal = p.camera_streams.find(
        (c: any) => c.type === 'internal',
      );
      if (internal) {
        expect(internal.url).toContain('/api/camera/proxy');
      }
    }
  });

  test('chamber temp row only shown for printers with a chamber heater', async ({
    page,
  }) => {
    await page.goto('/');
    // p1s has no chamber heater (no Model set → IsH2S("") is false).
    await expect(
      page.locator('#printer-p1s .temp-row[data-chamber]'),
    ).toHaveCount(0);
    // h2s has a chamber heater (Model: H2S).
    await expect(
      page.locator('#printer-h2s .temp-row[data-chamber]'),
    ).toHaveCount(1);
    // u1 (Snapmaker) never has a chamber heater.
    await expect(
      page.locator('#printer-u1 .temp-row[data-chamber]'),
    ).toHaveCount(0);
  });

  // K-080: toggleLight() must update window._printerCache optimistically,
  // not just the DOM, so a stale printer_update (carrying the pre-toggle
  // light state, as would happen if it raced an in-flight /light POST)
  // doesn't snap the toggle back before the command lands. Regression test
  // for the fix in onboarding.go's toggleLight().
  test('optimistic light toggle survives a racing stale WS update', async ({
    page,
  }) => {
    // Block the real WebSocket connection so genuine printer_update pushes
    // (these test printers cycle through connection-error states) can't
    // interfere with the deterministic race we're simulating below.
    await silenceWebSocket(page);

    await page.goto('/');
    await expect(page.locator('#printer-u1 [data-light] .toggle input')).toBeAttached();

    // Hold the /light POST pending so we can inject a "stale" WS-style
    // update while the optimistic toggle's fetch is still in flight —
    // mirrors the real race between a WS push and a slower fetch response.
    let resolveLight: () => void;
    const lightPending = new Promise<void>((resolve) => {
      resolveLight = resolve;
    });
    await page.route('**/api/printers/u1/light', async (route) => {
      await lightPending;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'ok' }),
      });
    });

    const initiallyOn = await page.evaluate(
      () => (window as any)._printerCache['u1'].light_on === true,
    );

    // Click triggers toggleLight(), which optimistically flips the DOM and
    // (post-fix) window._printerCache — then the fetch above blocks. The
    // checkbox itself is visually hidden (opacity: 0, styled via .slider),
    // so click the visible slider — clicking the wrapping <label> forwards
    // the click to its associated input, same as a real user interaction.
    await page.locator('#printer-u1 [data-light] .toggle .slider').click();

    await expect(
      page.locator('#printer-u1 [data-light] .toggle input'),
    ).toBeChecked({ checked: !initiallyOn });
    await expect
      .poll(() =>
        page.evaluate(
          () => (window as any)._printerCache['u1'].light_on,
        ),
      )
      .toBe(!initiallyOn);

    // Simulate a stale printer_update arriving before the fetch resolves —
    // same shape connectWebSocket()'s onmessage handler processes, carrying
    // the printer's light state from before this toggle took effect.
    await page.evaluate((staleLightOn) => {
      const w = window as any;
      const merged = w.mergeWithCache({ id: 'u1', light_on: staleLightOn });
      w.updateCard(merged);
    }, initiallyOn);

    // The optimistic value must survive the stale update, in both the DOM
    // and the cache — this is the crux of K-080.
    await expect(
      page.locator('#printer-u1 [data-light] .toggle input'),
    ).toBeChecked({ checked: !initiallyOn });
    expect(
      await page.evaluate(() => (window as any)._printerCache['u1'].light_on),
    ).toBe(!initiallyOn);

    // Unblock the pending fetch and let it settle — the "pending" marker
    // toggleLight() sets should clear afterward, so the *next* WS update
    // (genuinely newer server state, not stale) is applied normally rather
    // than being suppressed forever.
    resolveLight!();
    await expect
      .poll(() =>
        page.evaluate(
          () => !!(window as any)._pendingFields?.['u1']?.light_on,
        ),
      )
      .toBe(false);

    await page.evaluate((newerLightOn) => {
      const w = window as any;
      const merged = w.mergeWithCache({ id: 'u1', light_on: newerLightOn });
      w.updateCard(merged);
    }, initiallyOn);

    // A real subsequent update is not suppressed — it reflects here even
    // though it happens to match the pre-toggle value (e.g. someone else
    // toggled the light back, or this is the driver's own eventual report).
    await expect(
      page.locator('#printer-u1 [data-light] .toggle input'),
    ).toBeChecked({ checked: initiallyOn });
    expect(
      await page.evaluate(() => (window as any)._printerCache['u1'].light_on),
    ).toBe(initiallyOn);
  });

  // K-081: movement/homing control pad (jog X/Y/Z + Home All). u1 (Snapmaker)
  // is used throughout because the stub fleet makes it deterministically
  // online+idle (the Bambu test printers require real cloud credentials — see
  // the chamber temp row test above).
  test.describe('Movement pad', () => {
    // The pad lives inside a collapsed <details> since the #27 card redesign,
    // so anything that clicks a jog button has to open it first, exactly the way
    // a user reaches it. Assertions about enabled/disabled state do not — those
    // do not require visibility.
    const openMovementPad = async (page: Page) => {
      await page.goto('/');
      const pad = page.locator('#printer-u1 .move-section-collapsible');
      await expect(pad).toBeAttached();
      if (!(await pad.evaluate((el) => (el as HTMLDetailsElement).open))) {
        await page.locator('#printer-u1 .move-section-summary').click();
      }
      expect(await pad.evaluate((el) => (el as HTMLDetailsElement).open)).toBe(
        true,
      );
    };

    test('jog and Home All buttons are disabled while printing, enabled while idle', async ({
      page,
    }) => {
      await page.goto('/');
      await expect(page.locator('#printer-u1 .jog-x-plus')).toBeAttached();

      // u1 starts idle in the test fixture — movement buttons should be enabled.
      await expect(page.locator('#printer-u1 .jog-x-plus')).toBeEnabled();
      await expect(page.locator('#printer-u1 .jog-z-plus')).toBeEnabled();
      await expect(page.locator('#printer-u1 .btn-home-all')).toBeEnabled();

      // Simulate a WS update putting the printer into "printing" — same
      // mergeWithCache()/updateCard() path a real printer_update message
      // takes (mirrors the optimistic-light-toggle test's WS simulation
      // above).
      await page.evaluate(() => {
        const w = window as any;
        const merged = w.mergeWithCache({ id: 'u1', state: 'printing' });
        w.updateCard(merged);
      });

      await expect(page.locator('#printer-u1 .jog-x-plus')).toBeDisabled();
      await expect(page.locator('#printer-u1 .jog-y-plus')).toBeDisabled();
      await expect(page.locator('#printer-u1 .jog-z-plus')).toBeDisabled();
      await expect(page.locator('#printer-u1 .btn-home-all')).toBeDisabled();

      // Switching back to idle re-enables them — this is the K-053-class
      // sync check: renderCard() and updateCard() must agree on which
      // buttons the .move-section disabled-toggle covers.
      await page.evaluate(() => {
        const w = window as any;
        const merged = w.mergeWithCache({ id: 'u1', state: 'idle' });
        w.updateCard(merged);
      });

      await expect(page.locator('#printer-u1 .jog-x-plus')).toBeEnabled();
      await expect(page.locator('#printer-u1 .btn-home-all')).toBeEnabled();
    });

    test('X/Y jog buttons send the jog request immediately with no confirmation', async ({
      page,
    }) => {
      let jogBody: any = null;
      await page.route('**/api/printers/u1/jog', async (route) => {
        jogBody = route.request().postDataJSON();
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ status: 'ok' }),
        });
      });

      await openMovementPad(page);
      await expect(page.locator('#printer-u1 .jog-x-plus')).toBeEnabled();

      // Default step size is the smallest/most conservative option (0.1mm).
      await expect(page.locator('#printer-u1 .step-select')).toHaveValue('0.1');

      // No confirmation dialog should appear for X/Y — fail the test if one does.
      page.once('dialog', (dialog) => {
        throw new Error('Unexpected dialog for X jog: ' + dialog.message());
      });

      await page.locator('#printer-u1 .jog-x-plus').click();

      await expect.poll(() => jogBody).not.toBeNull();
      expect(jogBody).toEqual({ x: 0.1, y: 0, z: 0 });

      // Y- with a larger step size selected.
      jogBody = null;
      await page.locator('#printer-u1 .step-select').selectOption('10');
      await page.locator('#printer-u1 .jog-y-minus').click();

      await expect.poll(() => jogBody).not.toBeNull();
      expect(jogBody).toEqual({ x: 0, y: -10, z: 0 });
    });

    test('Z jog button shows a confirmation dialog and only sends after confirming', async ({
      page,
    }) => {
      let jogBody: any = null;
      await page.route('**/api/printers/u1/jog', async (route) => {
        jogBody = route.request().postDataJSON();
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ status: 'ok' }),
        });
      });

      await openMovementPad(page);
      await expect(page.locator('#printer-u1 .jog-z-plus')).toBeEnabled();

      // Clicking Z+ shows the in-page confirmation modal (not a native
      // dialog), and must NOT send the request yet.
      await page.locator('#printer-u1 .jog-z-plus').click();
      await expect(page.locator('#zjog-modal-u1')).toBeVisible();
      await expect(page.locator('#zjog-modal-text-u1')).toContainText('Move Z by 0.1mm');
      expect(jogBody).toBeNull();

      // Cancel — must not send anything.
      await page.locator('#zjog-modal-u1 .btn-zjog-cancel').click();
      await expect(page.locator('#zjog-modal-u1')).toBeHidden();
      expect(jogBody).toBeNull();

      // Click Z+ again and confirm this time.
      await page.locator('#printer-u1 .jog-z-plus').click();
      await expect(page.locator('#zjog-modal-u1')).toBeVisible();
      await page.locator('#zjog-modal-u1 .btn-zjog-confirm').click();
      await expect(page.locator('#zjog-modal-u1')).toBeHidden();

      await expect.poll(() => jogBody).not.toBeNull();
      expect(jogBody).toEqual({ x: 0, y: 0, z: 0.1 });
    });

    test('Home All sends the home request with no confirmation', async ({
      page,
    }) => {
      let homeCalled = false;
      await page.route('**/api/printers/u1/home', async (route) => {
        homeCalled = true;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ status: 'ok' }),
        });
      });

      await openMovementPad(page);
      await expect(page.locator('#printer-u1 .btn-home-all')).toBeEnabled();

      page.once('dialog', (dialog) => {
        throw new Error('Unexpected dialog for Home All: ' + dialog.message());
      });

      await page.locator('#printer-u1 .btn-home-all').click();

      await expect.poll(() => homeCalled).toBe(true);
    });
  });

  // K-069: a live printer_update must never clobber a user's in-progress text
  // selection inside a .val span (e.g. selecting a temperature to copy it),
  // and should skip the DOM write entirely when the value hasn't actually
  // changed (the common case — updates arrive every 1-3s regardless of
  // whether the temp moved). Regression test for setValText(), the helper
  // used at all four .val write sites in updateCard()'s temperature block.
  //
  // This exercises setValText() directly (a plain global, like the other
  // onboarding.go helpers — see mergeWithCache() usage in the K-080 test
  // above) against a real .val span and the real Selection API, in isolation
  // from the rest of the update pipeline. Note that setValText() alone was
  // NOT sufficient to fix the user-reported bug: updateCard() unconditionally
  // calls reorderCard() at the end, and reorderCard() used to unconditionally
  // call insertBefore()/appendChild() to place the card — even a "no-op"
  // reorder detaches and reattaches the node, which collapses any live
  // selection inside it regardless of setValText()'s own guard. See the
  // "a full printer_update through updateCard()..." test below, which
  // exercises the real mergeWithCache()->updateCard()->reorderCard() pipeline
  // end-to-end (this test deliberately does not, to isolate setValText()).
  test('setValText skips unchanged writes and does not clobber an active selection', async ({
    page,
  }) => {
    await page.goto('/');
    const bedVal = page.locator('#printer-u1 .temp-row .val').first();
    await expect(bedVal).toBeAttached();
    const originalText = await bedVal.textContent();
    expect(originalText).toBeTruthy();

    // Programmatically select all the text inside the .val span, mirroring
    // a user selecting the value to copy it.
    await page.evaluate(() => {
      const el = document.querySelector('#printer-u1 .temp-row .val')!;
      const range = document.createRange();
      range.selectNodeContents(el);
      const sel = window.getSelection()!;
      sel.removeAllRanges();
      sel.addRange(range);
    });

    const isSelected = async () =>
      page.evaluate(() => {
        const el = document.querySelector('#printer-u1 .temp-row .val');
        const sel = window.getSelection();
        return (
          !!sel &&
          !sel.isCollapsed &&
          !!el &&
          el.contains(sel.anchorNode) &&
          sel.toString().length > 0
        );
      });
    expect(await isSelected()).toBe(true);

    // 1. Call setValText() with the SAME text — should no-op on the
    // unchanged-text check before it even looks at the selection, but
    // either guard suffices here.
    await page.evaluate((text) => {
      const w = window as any;
      const el = document.querySelector('#printer-u1 .temp-row .val');
      w.setValText(el, text);
    }, originalText);

    expect(await bedVal.textContent()).toBe(originalText);
    expect(await isSelected()).toBe(true);

    // 2. Call setValText() with DIFFERENT text while the selection is still
    // active. Per the card's spec, setValText() must not clobber an active
    // selection even when the value genuinely changed — the display write
    // is deferred until the user clears their selection, same tradeoff
    // setTargetInput() already makes for a focused input.
    const differentText = '999.9°C';
    await page.evaluate((text) => {
      const w = window as any;
      const el = document.querySelector('#printer-u1 .temp-row .val');
      w.setValText(el, text);
    }, differentText);

    expect(await bedVal.textContent()).toBe(originalText);
    expect(await isSelected()).toBe(true);

    // 3. Clear the selection and call setValText() with the same changed
    // text again — the guard must only defer the write, not permanently
    // suppress it.
    await page.evaluate(() => window.getSelection()!.removeAllRanges());
    await page.evaluate((text) => {
      const w = window as any;
      const el = document.querySelector('#printer-u1 .temp-row .val');
      w.setValText(el, text);
    }, differentText);

    await expect(bedVal).toHaveText(differentText);
  });

  // K-069 follow-up: setValText() alone is not enough. updateCard() (the
  // real handler for every WS printer_update, ~1-3s cadence) unconditionally
  // calls reorderCard() at the end, and reorderCard() used to unconditionally
  // call insertBefore()/appendChild() to place the card — even when the
  // card's sort position hadn't actually changed. Per the DOM spec, moving a
  // node (detach + reinsert) collapses any active Selection anchored inside
  // it, regardless of setValText()'s own guard. This test drives a
  // printer_update through the REAL mergeWithCache()/updateCard() pipeline
  // (unlike the test above, which calls setValText() directly) to prove the
  // end-to-end path — setValText()'s no-op write guard plus reorderCard()'s
  // no-op move guard together — no longer clobbers the user's selection.
  test('a full printer_update through updateCard() does not clobber an active selection when sort position is unchanged', async ({
    page,
  }) => {
    // Block the real WebSocket so genuine printer_update pushes (these test
    // printers cycle through connection-error states) can't race the
    // deterministic update simulated below — same precaution as the K-080 test.
    await silenceWebSocket(page);

    await page.goto('/');
    const bedVal = page.locator('#printer-u1 .temp-row .val').first();
    await expect(bedVal).toBeAttached();
    const originalText = await bedVal.textContent();
    expect(originalText).toBeTruthy();

    const originalOrder = await page.evaluate(() =>
      Array.from(document.querySelectorAll('#printer-list .card')).map(
        (c) => c.id,
      ),
    );

    // Select the text inside the .val span, mirroring a user copying it.
    await page.evaluate(() => {
      const el = document.querySelector('#printer-u1 .temp-row .val')!;
      const range = document.createRange();
      range.selectNodeContents(el);
      const sel = window.getSelection()!;
      sel.removeAllRanges();
      sel.addRange(range);
    });

    const isSelected = async () =>
      page.evaluate(() => {
        const el = document.querySelector('#printer-u1 .temp-row .val');
        const sel = window.getSelection();
        return (
          !!sel &&
          !sel.isCollapsed &&
          !!el &&
          el.contains(sel.anchorNode) &&
          sel.toString().length > 0
        );
      });
    expect(await isSelected()).toBe(true);

    // Push a printer_update carrying the SAME bed_temp (parsed back out of
    // the rendered text) and no other fields — mergeWithCache() layers it
    // onto the cached printer, so state/name (and therefore reorderCard()'s
    // sort position) are untouched, exactly matching the common case of a
    // WS push arriving with no actual change. This goes through the real
    // mergeWithCache()->updateCard() pipeline, including its trailing
    // reorderCard(p.id) call — the exact path the prior setValText()-only
    // test above deliberately avoided.
    await page.evaluate(() => {
      const w = window as any;
      const cached = w._printerCache['u1'];
      const merged = w.mergeWithCache({ id: 'u1', bed_temp: cached.bed_temp });
      w.updateCard(merged);
    });

    // The selection must survive the full pipeline, and the card must stay
    // in the same position (proving reorderCard() genuinely no-opped rather
    // than "coincidentally" landing in the same place).
    expect(await bedVal.textContent()).toBe(originalText);
    expect(await isSelected()).toBe(true);
    const orderAfter = await page.evaluate(() =>
      Array.from(document.querySelectorAll('#printer-list .card')).map(
        (c) => c.id,
      ),
    );
    expect(orderAfter).toEqual(originalOrder);
  });

  // Companion to the no-op reorder test above: make sure the "skip if
  // already correct" guard added to reorderCard() doesn't also suppress a
  // GENUINE reorder. The Bambu-backed test printers (p1s/h2s) don't render
  // in this sandbox (they require real Bambu cloud auth — same pre-existing
  // gap as the "chamber temp row" test above), so this injects a second,
  // synthetic card via the real renderCard() helper (a plain global, like
  // the other onboarding.go helpers used throughout this file) rather than
  // depending on Bambu connectivity. Named so it alphabetically sorts after
  // "Snapmaker U1" while idle, then forced into the failed-print tier
  // (sortPriority() 0, the top tier) to prove it actually moves to the front of
  // #printer-list.
  test('reorderCard still moves a card when its sort position genuinely changes', async ({
    page,
  }) => {
    await silenceWebSocket(page);
    await page.goto('/');
    await waitForFleet(page);
    await expect(page.locator('#printer-u1')).toBeAttached();

    await page.evaluate(() => {
      const w = window as any;
      const synthetic = {
        id: 'zz-synthetic',
        name: 'ZZ Synthetic Printer',
        state: 'idle',
        online: true,
        progress: 0,
        remaining_time: 0,
        current_file: null,
        current_layer: 0,
        total_layers: 0,
        bed_temp: 20,
        bed_target_temp: null,
        nozzle_temp: 20,
        nozzle_target_temp: null,
        chamber_temp: null,
        chamber_target_temp: null,
        hms_errors: [],
        hms_warnings: [],
      };
      w._printerCache['zz-synthetic'] = synthetic;
      document
        .getElementById('printer-list')!
        .insertAdjacentHTML('beforeend', w.renderCard(synthetic));
    });
    await expect(page.locator('#printer-zz-synthetic')).toBeAttached();

    const orderBefore = await page.evaluate(() =>
      Array.from(document.querySelectorAll('#printer-list .card')).map(
        (c) => c.id,
      ),
    );
    // Idle sorts last (sortPriority() returns 2 for 'idle'), and "ZZ..."
    // sorts after "Snapmaker U1" alphabetically either way, so the synthetic
    // card must already be last — otherwise forcing it to 'error' below
    // wouldn't prove a move.
    expect(orderBefore[orderBefore.length - 1]).toBe('printer-zz-synthetic');

    await page.evaluate(() => {
      const w = window as any;
      const merged = w.mergeWithCache({
        id: 'zz-synthetic',
        state: 'error',
        // A bare 'error' is a standing maintenance fault since #42 and sorts in
        // tier 2 — below the live prints, and level with the Bambu test printers
        // the stub fleet leaves in that tier. print_failed is what puts a card
        // at the very top (tier 0), which is the move this asserts.
        print_failed: true,
      });
      w.updateCard(merged);
    });

    await expect(page.locator('#printer-zz-synthetic .tag')).toHaveText(
      'error',
    );
    const orderAfter = await page.evaluate(() =>
      Array.from(document.querySelectorAll('#printer-list .card')).map(
        (c) => c.id,
      ),
    );
    // A failed print is the top tier (sortPriority() returns 0 for
    // error+print_failed), so the synthetic card must now be the first card in
    // the DOM.
    expect(orderAfter[0]).toBe('printer-zz-synthetic');
    expect(orderAfter).not.toEqual(orderBefore);
  });

  // The progress row shows the print time beside the percentage, as
  // "remaining / total". Every number in it comes from the driver, never from a
  // guess: Bambu sends remaining_time plus an elapsed_time the server measures
  // (total = the two summed), Snapmaker sends elapsed_time plus a total_time
  // parsed from the slicer estimate in the G-code filename (and the remaining
  // derived from those), and a driver that has only elapsed_time shows that
  // bare elapsed time. An elapsed_time of 0 means "unknown" — e.g. the
  // dashboard restarted mid-print — and degrades to the bare remaining time
  // rather than a bogus "1h 20m / 1h 20m". Cards are synthetic because the
  // Bambu-backed test printers need real cloud auth to render at all (same
  // pre-existing gap as the tests above).
  test.describe('progress time summary', () => {
    const syntheticPrinter = {
      id: 'zz-time',
      name: 'ZZ Time Printer',
      state: 'printing',
      online: true,
      progress: 0,
      remaining_time: 0,
      elapsed_time: 0,
      total_time: 0,
      current_file: null,
      current_layer: 0,
      total_layers: 0,
      bed_temp: 20,
      bed_target_temp: null,
      nozzle_temp: 20,
      nozzle_target_temp: null,
      chamber_temp: null,
      chamber_target_temp: null,
      hms_errors: [],
      hms_warnings: [],
    };

    // Renders a synthetic card from `status` and returns the two halves of its
    // progress row: the percentage and the time summary beside it.
    const renderProgressRow = async (
      page: Page,
      status: Record<string, unknown>,
    ): Promise<{ percent: string; time: string }> => {
      await silenceWebSocket(page);
      await page.goto('/');
      // Let the page's own initial loadPrinters() land before inserting the
      // synthetic card. It replaces #printer-list's contents wholesale, so a
      // card inserted while that fetch is still in flight is wiped a moment
      // later — invisible to a test that reads the card inside the same
      // evaluate, but fatal to one (updateCard below) that comes back for a
      // second round-trip and finds its card gone.
      await waitForFleet(page);
      return page.evaluate((override) => {
        const w = window as any;
        const printer = { ...override };
        w._printerCache['zz-time'] = printer;
        document
          .getElementById('printer-list')!
          .insertAdjacentHTML('beforeend', w.renderCard(printer));
        const spans = document.querySelectorAll(
          '#printer-zz-time .progress-text span',
        );
        return {
          percent: spans[0].textContent!.trim(),
          time: spans[1].textContent!.trim(),
        };
      }, { ...syntheticPrinter, ...status });
    };

    test('shows remaining / total when the driver reports both', async ({
      page,
    }) => {
      // 4800s remaining + 6480s elapsed = 11280s (3h 8m) total.
      const { percent, time } = await renderProgressRow(page, {
        progress: 0.45,
        remaining_time: 4800,
        elapsed_time: 6480,
      });
      expect(percent).toBe('45.0%');
      expect(time).toBe('1h 20m / 3h 8m');
    });

    test('prefers the driver-reported total over the elapsed sum', async ({
      page,
    }) => {
      // Snapmaker path: the driver parsed "3h20m" out of the filename and
      // counted 1h20m off it. The reported total wins over remaining+elapsed
      // (which would have said 3h 8m) because it is the slicer's own figure.
      const { time } = await renderProgressRow(page, {
        progress: 0.45,
        remaining_time: 4800,
        elapsed_time: 6480,
        total_time: 12000,
      });
      expect(time).toBe('1h 20m / 3h 20m');
    });

    test('shows remaining counted off the total when the driver reports no remaining', async ({
      page,
    }) => {
      // A total with nothing left to go: the countdown is total - elapsed, and
      // a job that has overrun its estimate clamps to 0h 0m rather than going
      // negative.
      const { time } = await renderProgressRow(page, {
        progress: 0.9,
        elapsed_time: 10800,
        total_time: 12000,
      });
      expect(time).toBe('0h 20m / 3h 20m');
    });

    test('shows the bare elapsed time when that is all the driver reports', async ({
      page,
    }) => {
      // No estimate in the filename and no remaining time: the card says what
      // has been printed and invents nothing. Extrapolating a total from
      // progress used to land here and produced wildly wrong figures early in a
      // long job (a 16h 33m print at 2.4% claimed 19h 59m), so it is gone.
      const { time } = await renderProgressRow(page, {
        progress: 0.25,
        elapsed_time: 3600,
      });
      expect(time).toBe('1h 0m');
    });

    test('falls back to the bare remaining time when elapsed is unknown', async ({
      page,
    }) => {
      const { time } = await renderProgressRow(page, { remaining_time: 4800 });
      expect(time).toBe('1h 20m');
    });

    test('shows no time at all when the printer is idle', async ({ page }) => {
      const { time } = await renderProgressRow(page, { state: 'idle' });
      expect(time).toBe('');
    });

    test('updateCard refreshes the summary on a live printer_update', async ({
      page,
    }) => {
      await renderProgressRow(page, { state: 'idle' });

      await page.evaluate(() => {
        const w = window as any;
        w.updateCard(
          w.mergeWithCache({
            id: 'zz-time',
            state: 'printing',
            progress: 0.62,
            remaining_time: 4800,
            elapsed_time: 6480,
          }),
        );
      });

      await expect(
        page.locator('#printer-zz-time .progress-text span').nth(1),
      ).toHaveText('1h 20m / 3h 8m');
    });
  });
});

// Out of sync: when the dashboard loses the printer it keeps showing the last
// state it actually received and says so, instead of wiping the card to a blank
// error and tearing the camera feed down. The server owns that cache (see
// PrinterStatus.Stale and camera.FrameCache); these tests drive the frontend
// with the payloads it produces. Cards are synthetic for the same reason as
// the tests above: the real test printers need cloud auth to render.
test.describe('Out of sync', () => {
  const lastUpdate = 1_760_000_000_000;

  const livePrinter = {
    id: 'zz-oos',
    name: 'ZZ Out Of Sync',
    type: 'snapmaker',
    online: true,
    // Explicit, because mergeWithCache() keeps every cached key an update omits
    // and the Go field has no omitempty — so a real recovery push always carries
    // stale:false. Left implicit here, a "recovered" update could never clear an
    // outage the card was already showing.
    stale: false,
    state: 'printing',
    progress: 0.42,
    remaining_time: 0,
    elapsed_time: 600,
    current_file: 'cube.gcode',
    current_layer: 10,
    total_layers: 20,
    bed_temp: 60,
    bed_target_temp: 60,
    nozzle_temp: 210,
    nozzle_target_temp: 220,
    chamber_temp: null,
    chamber_target_temp: null,
    has_chamber: false,
    // Four toolheads: the regression the user reported was these vanishing.
    nozzle_temps: [
      { index: 0, actual: 210, target: 220 },
      { index: 1, actual: 31, target: 0 },
      { index: 2, actual: 30, target: 0 },
      { index: 3, actual: 29, target: 0 },
    ],
    camera_streams: [
      {
        url: '/api/camera/proxy?url=http%3A%2F%2F127.0.0.1%3A18081%2Fwebcam%2Fstream.mjpg',
        type: 'internal',
        label: 'Camera',
      },
    ],
    hms_errors: [],
    hms_warnings: [],
  };

  // The status the server serves once the printer has been unreachable long
  // enough to count as a hard outage: same readings, plus the stale flags.
  const stalePrinter = {
    ...livePrinter,
    online: false,
    stale: true,
    stale_reason:
      'status poll failed: http request: Get "http://127.0.0.1:18081/api/printer": context deadline exceeded',
    last_update: lastUpdate,
  };

  const mountCard = async (
    page: Page,
    status: Record<string, unknown> & { id: string },
  ) => {
    await silenceWebSocket(page);
    await page.goto('/');
    await waitForFleet(page);
    await page.evaluate((printer) => {
      const w = window as any;
      w._printerCache[printer.id] = printer;
      document
        .getElementById('printer-list')!
        .insertAdjacentHTML('beforeend', w.renderCard(printer));
      // renderCard() always emits the bell hidden — loadPrinters() is what
      // calls refreshCardOverlays() once the markup is in the DOM, and a test
      // that mounts a card by hand has to do the same or the notice chip never
      // appears.
      w.refreshCardOverlays(document.getElementById('printer-' + printer.id));
    }, status);
  };

  test('a stale status renders with its readings intact and an out-of-sync dot', async ({
    page,
  }) => {
    await mountCard(page, stalePrinter);

    const card = page.locator('#printer-zz-oos');
    // No second badge in the header: the connection dot is the one place that
    // says whether the dashboard can see the printer.
    await expect(card.locator('.tag.stale')).toHaveCount(0);
    // The last known state survives and keeps its own colour — a printer that
    // went unreachable mid-print is still shown printing, because it is.
    await expect(card.locator('.tag')).toHaveText('printing');

    // The dot goes amber and stays unlabeled; the explanation is its tooltip.
    const dot = card.locator('.card-online');
    await expect(dot).toHaveClass(/stale/);
    await expect(dot).toHaveText('');
    await expect(dot).toHaveAttribute('title', /Out of sync \u2014 last seen/);
    await expect(dot).toHaveAttribute('title', /context deadline exceeded/);

    // The written-out notice lives behind the header bell, like every other
    // notice: the chip appears and counts it, and it is not fatal, so the chip
    // is the quiet amber rather than the red shaking one.
    const chip = card.locator('.notice-chip');
    await expect(chip).toBeVisible();
    await expect(chip.locator('.notice-count')).toHaveText('1');
    await expect(chip).not.toHaveClass(/has-error/);

    await chip.click();
    const banner = card.locator('.stale-banner');
    await expect(banner).toBeVisible();
    await expect(banner).toContainText('Out of sync');
    // The driver's reason carries a quoted URL; it must not arrive
    // double-escaped as &quot; (the bug the old banner had).
    await expect(banner).toContainText('context deadline exceeded');
    await expect(banner).not.toContainText('&quot;');

    // Bed + 4 nozzles, none lost.
    await expect(card.locator('.temp-row')).toHaveCount(5);
    await expect(card.locator('.temp-row').nth(4)).toContainText('Nozzle 4');
    await expect(card.locator('.filename')).toHaveText('cube.gcode');
    await expect(card.locator('.layer-info')).toHaveText('Layer 10 / 20');
    await expect(card.locator('.progress-text span').first()).toHaveText(
      '42.0%',
    );

    // Commands are guesses while blind — the backend rejects them anyway.
    await expect(card.locator('button[onclick*="pause"]')).toBeDisabled();
    await expect(card.locator('button[onclick*="cancel"]')).toBeDisabled();
    await expect(card.locator('[data-light] input')).toBeDisabled();
  });

  test('a live card transitions to out of sync without losing anything', async ({
    page,
  }) => {
    await mountCard(page, livePrinter);
    const card = page.locator('#printer-zz-oos');
    await expect(card.locator('.card-online')).toHaveClass(/yes/);
    await expect(card.locator('.card-online')).toHaveAttribute('title', 'Online');
    await expect(card.locator('button[onclick*="pause"]')).toBeEnabled();

    // This is exactly what a WS printer_update delivers when the driver
    // declares the outage: the merged status, stale flags added.
    await page.evaluate((printer) => {
      const w = window as any;
      w.updateCard(w.mergeWithCache(printer));
    }, stalePrinter);

    await expect(card.locator('.card-online')).toHaveClass(/stale/);
    await expect(card.locator('.card-online')).toHaveAttribute(
      'title',
      /Out of sync/,
    );
    await expect(card.locator('.tag')).toHaveText('printing');
    // The bell has to appear on the update, not just on the first render: the
    // notice is unreachable while the chip is hidden at zero.
    await expect(card.locator('.notice-chip')).toBeVisible();
    await expect(card.locator('.notice-count')).toHaveText('1');
    await expect(card.locator('.temp-row')).toHaveCount(5);
    await expect(card.locator('.temp-row').nth(1)).toContainText('210.0');
    await expect(card.locator('.filename')).toHaveText('cube.gcode');
    await expect(card.locator('button[onclick*="pause"]')).toBeDisabled();
  });

  test('recovery clears the out-of-sync dot', async ({ page }) => {
    await mountCard(page, stalePrinter);
    const card = page.locator('#printer-zz-oos');
    await expect(card.locator('.card-online')).toHaveClass(/stale/);

    await page.evaluate((printer) => {
      const w = window as any;
      w.updateCard(w.mergeWithCache(printer));
    }, livePrinter);

    await expect(card.locator('.card-online')).toHaveClass(/yes/);
    await expect(card.locator('.card-online')).toHaveAttribute('title', 'Online');
    // Recovery has to take the notice away too, or the bell keeps counting an
    // outage that ended.
    await expect(card.locator('.notice-chip')).toBeHidden();
    await expect(card.locator('.card-online.yes')).toHaveCount(1);
    await expect(card.locator('button[onclick*="pause"]')).toBeEnabled();
  });

  test('the camera keeps its last frame when the stream is only out of sync', async ({
    page,
  }) => {
    await page.route(
      '**/api/printers/zz-oos/camera-status',
      (route) =>
        void route.fulfill({
          json: {
            ok: false,
            error: 'camera stream unreachable',
            stale: true,
            has_frame: true,
            frame_age_seconds: 12,
          },
        }),
    );
    await mountCard(page, stalePrinter);

    await page.evaluate(() => {
      const w = window as any;
      const slot = document.getElementById('cam-zz-oos-0')!;
      w.checkCameraStatus('zz-oos', slot);
    });

    const notice = page.locator('#cam-zz-oos-0 .cam-error');
    await expect(notice).toBeVisible();
    await expect(notice).toHaveClass(/stale/);
    await expect(notice.locator('.cam-error-msg')).toContainText(
      'last frame 12s ago',
    );
    // The whole point of the server-side frame cache: the picture stays up.
    await expect(page.locator('#cam-zz-oos-0 img')).toBeVisible();
    // Scoped to this card's slot: every printer in the stub fleet renders a
    // camera block, so a bare .cam-refresh-btn matches four of them.
    await expect(
      page.locator('#cam-zz-oos-0 .cam-refresh-btn'),
    ).toBeVisible();
  });

  test('a camera with nothing cached still shows the hard error', async ({
    page,
  }) => {
    await page.route('**/api/printers/zz-oos/camera-status', (route) =>
      void route.fulfill({
        json: { ok: false, error: 'camera stream unreachable' },
      }),
    );
    await mountCard(page, stalePrinter);

    await page.evaluate(() => {
      const w = window as any;
      w.checkCameraStatus(
        'zz-oos',
        document.getElementById('cam-zz-oos-0')!,
      );
    });

    const notice = page.locator('#cam-zz-oos-0 .cam-error');
    await expect(notice).toBeVisible();
    await expect(notice).not.toHaveClass(/stale/);
    await expect(notice.locator('.cam-error-msg')).toHaveText(
      'camera stream unreachable',
    );
    await expect(page.locator('#cam-zz-oos-0 img')).toBeHidden();
  });
});

// An expired cloud sign-in is the one transport failure that never resolves
// itself, and the dashboard used to render it as a generic "Out of sync — last
// seen 1:21:26 PM · MQTT disconnected: pingresp not received, disconnecting"
// while the printer had actually been dark for eight days. These pin the three
// things the card now has to get right: the cause is named, the age is honest,
// and the fix is a click away.
test.describe('Expired sign-in', () => {
  const eightDaysAgo = Date.now() - 8 * 86_400_000;

  const lockedOutPrinter = {
    id: 'zz-auth',
    name: 'ZZ Locked Out',
    type: 'bambu',
    online: false,
    state: 'printing',
    progress: 0.42,
    remaining_time: 0,
    elapsed_time: 600,
    current_file: 'cube.gcode',
    current_layer: 10,
    total_layers: 20,
    bed_temp: 60,
    bed_target_temp: 60,
    nozzle_temp: 210,
    nozzle_target_temp: 220,
    chamber_temp: null,
    chamber_target_temp: null,
    has_chamber: false,
    stale: true,
    stale_reason:
      'Bambu Lab sign-in has expired, so live updates have stopped. The printer itself is fine — reconnect your Bambu account to resume.',
    auth_invalid: true,
    last_update: eightDaysAgo,
    hms_errors: [],
    hms_warnings: [],
  };

  const mount = async (
    page: Page,
    status: Record<string, unknown> & { id: string },
  ) => {
    await silenceWebSocket(page);
    await page.goto('/');
    await waitForFleet(page);
    await page.evaluate((printer) => {
      const w = window as any;
      w._printerCache[printer.id] = printer;
      document
        .getElementById('printer-list')!
        .insertAdjacentHTML('beforeend', w.renderCard(printer));
      // renderCard() always emits the bell hidden — loadPrinters() is what
      // calls refreshCardOverlays() once the markup is in the DOM, and a test
      // that mounts a card by hand has to do the same or the notice chip never
      // appears.
      w.refreshCardOverlays(document.getElementById('printer-' + printer.id));
    }, status);
  };

  test('names the cause, the age, and the fix', async ({ page }) => {
    await mount(page, lockedOutPrinter);
    const card = page.locator('#printer-zz-auth');

    const chip = card.locator('.notice-chip');
    await expect(chip).toBeVisible();
    await chip.click();

    const banner = card.locator('.auth-banner');
    await expect(banner).toBeVisible();
    await expect(banner).toContainText('sign-in has expired');
    // Eight days old must not read as "just now": the old label printed a bare
    // clock time, which is how a week-old outage looked like a fresh blip.
    await expect(banner).toContainText('last seen 8 days ago');
    await expect(banner).not.toContainText('pingresp');
    await expect(banner).not.toContainText('MQTT');
    // The fix has to be reachable from where the problem is described.
    await expect(banner.locator('a.auth-fix')).toHaveAttribute(
      'href',
      '/onboarding/bambu',
    );

    // The generic out-of-sync banner says the same thing with less to act on,
    // so it stands down rather than stacking two notices for one outage.
    await expect(card.locator('.stale-banner')).toBeHidden();
  });

  test('the bell counts it and treats it as fatal but not shaking', async ({
    page,
  }) => {
    await mount(page, lockedOutPrinter);
    const chip = page.locator('#printer-zz-auth .notice-chip');

    // One outage, one notification — the suppressed stale banner must not also
    // be counted.
    await expect(chip.locator('.notice-count')).toHaveText('1');
    // Red: nothing on this card works until someone signs in.
    await expect(chip).toHaveClass(/has-error/);
    // Not shaking: the shake is for something that just happened, and an
    // expired sign-in is a standing condition that would wobble forever.
    await expect(chip).not.toHaveClass(/shake/);
  });

  test('the header dot goes red, not amber', async ({ page }) => {
    await mount(page, lockedOutPrinter);
    const dot = page.locator('#printer-zz-auth .card-online');
    await expect(dot).toHaveClass(/auth/);
    await expect(dot).not.toHaveClass(/stale/);
    await expect(dot).toHaveAttribute('title', /sign-in has expired/);
  });

  test('re-authenticating withdraws the notice', async ({ page }) => {
    await mount(page, lockedOutPrinter);
    const card = page.locator('#printer-zz-auth');
    // The written-out notice lives inside the header bell's popover since the
    // #38 refactor, so the popover has to be open for "visible" to mean
    // anything. The update below leaves it open, so the second assertion reads
    // the same way the first does.
    await card.locator('.notice-chip').click();
    await expect(card.locator('.auth-banner')).toBeVisible();

    await page.evaluate(() => {
      const w = window as any;
      w.updateCard(
        w.mergeWithCache({
          id: 'zz-auth',
          online: true,
          stale: false,
          auth_invalid: false,
          state: 'printing',
        }),
      );
    });

    await expect(card.locator('.auth-banner')).toBeHidden();
    await expect(card.locator('.card-online')).toHaveClass(/yes/);
    await expect(card.locator('.notice-chip')).toBeHidden();
  });
});

// The list is ordered by what deserves attention, and a finished print is not
// more urgent than a running one. The bug #40 fixed: printerSortPriority let
// "complete" fall through to the active tier, so a P1S that ended hours ago beat
// a U1 printing right now purely on the A-Z tiebreak.
//
// Two sorts implement that contract and they have to agree:
//
//   * the server's, on /api/printers — printerSortPriority in server.go, pinned
//     by internal/server/printer_sort_test.go;
//   * the client's, on every WS update — reorderCard()'s JS mirror.
//
// These specs drive the client mirror. They used to stub /api/printers and
// expect the browser to re-sort the response, but the browser deliberately does
// not: loadPrinters() renders the order the server already put it in, so those
// expectations described a sort that never runs. (They were also written on a
// box with no working Playwright install and had never been executed — see the
// #40 commit message.)
test.describe('List order', () => {
  test('a running print sorts above a completed one', async ({ page }) => {
    const order = await sortViaReorderCard(page, [
      // "AAA Done" is both inserted first and alphabetically first, so only the
      // tier sort can demote it below the running printer.
      { ...base, id: 'done', name: 'AAA Done', state: 'complete' },
      { ...base, id: 'run', name: 'ZZZ Running', state: 'printing' },
      { ...base, id: 'rest', name: 'MMM Idle', state: 'idle' },
    ]);
    // printing is its own tier; idle and complete share the last tier and are
    // ordered A-Z within it — the same contract printerSortPriority implements
    // and printer_sort_test.go pins server-side.
    expect(order).toEqual(['printer-run', 'printer-done', 'printer-rest']);
  });

  test('a printer we are locked out of does not take the top slot', async ({
    page,
  }) => {
    const order = await sortViaReorderCard(page, [
      {
        ...base,
        id: 'blind',
        name: 'AAA Blind',
        state: 'error',
        online: false,
        auth_invalid: true,
        error_msg: 'Bambu Lab sign-in has expired',
      },
      { ...base, id: 'run', name: 'ZZZ Running', state: 'printing' },
    ]);
    // The lockout is the dashboard's problem, not a printer fault, and it is
    // permanent until a human fixes it — it must not bury the live print.
    expect(order).toEqual(['printer-run', 'printer-blind']);
  });
});

test.describe('Transport badge', () => {
  test('sits with the status dot, not with the state tag', async ({ page }) => {
    // The state tag answers "what is this printer doing". The badge answers
    // "how is the dashboard reaching it" — a connectivity fact that belongs
    // beside the status dot, not mixed into the print state.
    await page.route('**/api/printers', async (route) =>
      route.fulfill({
        json: {
          printers: [
            { ...base, id: 'lan', name: 'On LAN', state: 'printing', transport: 'lan' },
            { ...base, id: 'cloud', name: 'On Cloud', state: 'printing', transport: 'cloud' },
            { ...base, id: 'none', name: 'No Transport', state: 'printing' },
          ],
        },
      }),
    );
    await page.goto('/');
    await waitForFleet(page);

    const layout = await page.evaluate(() =>
      Array.from(document.querySelectorAll('#printer-list .card')).map((c) => {
        const group = c.querySelector('.card-status-group');
        return {
          id: c.id,
          badgeInGroup: !!group?.querySelector('.transport-badge'),
          dotInGroup: !!group?.querySelector('.card-online'),
          badgeBeforeTag: !!(
            c.querySelector('.tag') &&
            c.querySelector('.transport-badge') &&
            c.querySelector('.tag')!.compareDocumentPosition(c.querySelector('.transport-badge')!) &
              Node.DOCUMENT_POSITION_FOLLOWING
          ),
        };
      }),
    );

    const lan = layout.find((l) => l.id === 'printer-lan')!;
    expect(lan.badgeInGroup).toBe(true);
    expect(lan.dotInGroup).toBe(true);
    // Left-to-right order stays: state tag first, badge later in the group.
    expect(lan.badgeBeforeTag).toBe(true);

    // A printer with a single transport (Snapmaker) shows no badge, and the
    // group must still right-align the dot rather than collapse.
    const none = layout.find((l) => l.id === 'printer-none')!;
    expect(none.badgeInGroup).toBe(false);
    expect(none.dotInGroup).toBe(true);
  });

  test('is refreshed by websocket updates, not only by the initial render', async ({ page }) => {
    await page.route('**/api/printers', async (route) =>
      route.fulfill({ json: { printers: [{ ...base, id: 'p', name: 'P', state: 'printing' }] } }),
    );
    await page.goto('/');
    await waitForFleet(page);
    expect(await page.locator('#printer-p .transport-badge').count()).toBe(0);

    // Transport can change at runtime when a session fails over, so an update
    // arriving over the socket has to move the badge too. This drives the same
    // mergeWithCache -> updateCard path the websocket onmessage handler uses,
    // rather than a test-only entry point that could drift from it.
    await page.evaluate(() => {
      const w = window as unknown as {
        mergeWithCache: (p: object) => object;
        updateCard: (p: object) => void;
      };
      w.updateCard(w.mergeWithCache({ id: 'p', name: 'P', state: 'printing', transport: 'lan' }));
    });
    await expect(page.locator('#printer-p .transport-badge')).toHaveText('lan');
  });
});

test.describe('List order — error kinds', () => {
  test('a standing maintenance fault sorts below an active print', async ({ page }) => {
    // Both report state "error" vs "printing", but only the failed job is
    // urgent. The chronic case is a P1S that has been complaining about its SD
    // card for weeks while printing fine on request; it used to sit at the top
    // of the dashboard permanently and bury every live job.
    //
    // Driven through reorderCard() for the same reason as the 'List order'
    // specs above: the tier sort the client owns is what is under test.
    const order = await sortViaReorderCard(page, [
      { ...base, id: 'fault', name: 'AAA Standing Fault', state: 'error', print_failed: false },
      { ...base, id: 'run', name: 'ZZZ Running', state: 'printing' },
      { ...base, id: 'dead', name: 'MMM Failed Print', state: 'error', print_failed: true },
    ]);
    expect(order).toEqual(['printer-dead', 'printer-run', 'printer-fault']);
  });
});

test.describe('HMS dismissal', () => {
  // The reported bug: an owner dismissed the H2S motor-noise notice ("The motor
  // noise cancellation feature needs to be updated; please recalibrate.") and
  // it came straight back. Part of that was server-side, but the part the
  // frontend owns is the browser cache merge — these specs drive the real
  // mergeWithCache()/updateCard() path so a regression in either direction is
  // caught here rather than on a printer.
  const motorNoise = {
    code: 'HMS_0300-2E00-0003-0001',
    module: 'mc',
    severity: 'common',
    message:
      'The motor noise cancellation feature needs to be updated; please recalibrate.',
  };

  const hmsPrinter = {
    id: 'zz-hms',
    name: 'ZZ H2S',
    type: 'bambu',
    online: true,
    state: 'printing',
    progress: 0.33,
    remaining_time: 6000,
    elapsed_time: 3000,
    current_file: 'plate_1.gcode',
    current_layer: 12,
    total_layers: 144,
    bed_temp: 55,
    bed_target_temp: 55,
    nozzle_temp: 220,
    nozzle_target_temp: 220,
    chamber_temp: 32,
    chamber_target_temp: 0,
    has_chamber: true,
    hms_errors: [],
    hms_warnings: [motorNoise],
  };

  const mount = async (
    page: Page,
    status: Record<string, unknown> & { id: string },
  ) => {
    await silenceWebSocket(page);
    await page.goto('/');
    await waitForFleet(page);
    await page.evaluate((printer) => {
      const w = window as any;
      w._printerCache[printer.id] = printer;
      document
        .getElementById('printer-list')!
        .insertAdjacentHTML('beforeend', w.renderCard(printer));
      w.refreshCardOverlays(document.getElementById('printer-' + printer.id));
    }, status);
  };

  // Pushes `update` through the same two calls the WebSocket handler makes, so
  // the merge is exercised and not just the render.
  const push = async (page: Page, update: Record<string, unknown>) => {
    await page.evaluate((patch) => {
      const w = window as any;
      w.updateCard(w.mergeWithCache(patch));
    }, update);
  };

  const hmsRows = (page: Page) =>
    page.locator('#printer-zz-hms .hms-row[data-hms-code]');

  test('a push reporting no HMS entries removes the rendered rows', async ({
    page,
  }) => {
    await mount(page, hmsPrinter);
    await expect(hmsRows(page)).toHaveCount(1);

    // The server sends hms_warnings: [] once the code is dismissed or cleared.
    // An empty array has to win over the cached non-empty one — that is the
    // whole reason both keys are serialized without omitempty.
    await push(page, { id: 'zz-hms', hms_errors: [], hms_warnings: [] });
    await expect(hmsRows(page)).toHaveCount(0);
  });

  test('a push that omits the HMS keys leaves the cached rows alone', async ({
    page,
  }) => {
    await mount(page, hmsPrinter);

    // The counterpart of the test above, and the reason it can pass: a delta
    // report that says nothing about HMS must not be read as "nothing to
    // report". mergeWithCache only lets a present field override, so the rows
    // survive — which is exactly why an *empty* array must be present rather
    // than omitted when the server means "cleared".
    await push(page, { id: 'zz-hms', progress: 0.5 });
    await expect(hmsRows(page)).toHaveCount(1);
    await expect(hmsRows(page).first()).toHaveAttribute(
      'data-hms-code',
      motorNoise.code,
    );
  });

  test('the Dismiss button says what dismissing actually does', async ({
    page,
  }) => {
    await mount(page, hmsPrinter);
    // The Bambu protocol has no command that clears an HMS entry, so the only
    // honest description of this control is "hides it here". Asserted as a
    // substring of the title rather than the whole sentence so rewording the
    // tail does not break the spec, but the claim itself has to stay.
    await expect(hmsRows(page).locator('.hms-dismiss')).toHaveAttribute(
      'title',
      /hides this notice on this dashboard only/i,
    );
  });

  test('the popover notes that dismissal is local, and only when there is something to dismiss', async ({
    page,
  }) => {
    await mount(page, hmsPrinter);
    const note = page.locator('#printer-zz-hms .hms-note');
    await expect(note).toHaveCount(1);
    await expect(note).toContainText('hides the notice here only');

    // Once the last dismissible row is gone the explanation goes with it — a
    // footnote describing a control nobody can reach is its own little lie.
    await push(page, { id: 'zz-hms', hms_errors: [], hms_warnings: [] });
    await expect(note).toHaveCount(0);
  });

  test('an advisory-only popover gets no dismissal footnote', async ({
    page,
  }) => {
    await mount(page, {
      ...hmsPrinter,
      hms_warnings: [],
      advisories: [
        {
          source: 'print_error',
          code: '0500-C011',
          message: 'SD card is degraded',
        },
      ],
    });
    // Advisories render as .hms-row but carry no Dismiss button (the printer
    // re-asserts them until the underlying condition is fixed), so there is
    // nothing for the note to explain.
    await expect(page.locator('#printer-zz-hms .hms-row[data-hms-code]')).toHaveCount(0);
    await expect(page.locator('#printer-zz-hms .hms-note')).toHaveCount(0);
    await expect(page.locator('#printer-zz-hms .hms-row[data-advisory-source]')).toHaveCount(1);
  });
});

// ---------------------------------------------------------------------------
// KAN-109 — U1 toolhead filament panel
//
// The Snapmaker U1 feeds each of its four toolheads from its own motorised
// channel, and the dashboard now shows that with the same visual language as a
// Bambu AMS panel: one slot per toolhead, colour swatch, material, empty
// styling, active highlight. The stub U1 (tests/stub/snapmaker.js) answers
// /printer/objects/query with the object shapes a live U1 was observed to
// return — T0 PLA (3366CCFF) and T1 PETG (00AA7FFF) loaded, T2/T3 empty, T0
// active — so these specs run against the real driver parse path, not a
// hand-written status, except where a spec deliberately injects one.
// ---------------------------------------------------------------------------
test.describe('U1 toolheads', () => {
  const slot = (page: Page, i: number) =>
    page.locator(`#printer-u1 [data-toolhead="${i}"]`);

  // The panel only appears once the driver's query poll has filled the status,
  // so every spec here waits for the four channels rather than racing them.
  const waitForPanel = async (page: Page) => {
    await page.goto('/');
    await waitForFleet(page);
    await page.waitForFunction(() => {
      const heads = (window as any)._printerCache['u1']?.toolheads;
      return Array.isArray(heads) && heads.length === 4;
    });
    await expect(page.locator('#printer-u1 .toolhead-section')).toBeVisible();
  };

  test('loaded channels show their colour swatch and material', async ({
    page,
  }) => {
    await waitForPanel(page);

    const section = page.locator('#printer-u1 .toolhead-section');
    // Exactly one section: updateCard() replaces it wholesale rather than
    // filling it, so live updates cannot stack duplicates.
    await expect(section).toHaveCount(1);
    await expect(section.locator('.ams-label')).toHaveText('Toolheads');
    // Four slots, labelled T0-T3 — toolheads, not "AMS unit" slots.
    await expect(section.locator('.ams-tray')).toHaveCount(4);
    for (let i = 0; i < 4; i++) {
      await expect(slot(page, i).locator('.ams-tray-id')).toHaveText(`T${i}`);
    }

    await expect(slot(page, 0).locator('.ams-color')).toHaveAttribute(
      'style',
      /background-color:\s*#3366CCFF/,
    );
    await expect(slot(page, 0).locator('.ams-tray-type')).toHaveText('PLA');
    await expect(slot(page, 0).locator('.ams-tray-remaining')).toHaveText(
      'StubSpeed',
    );

    await expect(slot(page, 1).locator('.ams-color')).toHaveAttribute(
      'style',
      /background-color:\s*#00AA7FFF/,
    );
    await expect(slot(page, 1).locator('.ams-tray-type')).toHaveText('PETG');

    // A loaded slot is not dimmed the way an empty one is.
    await expect(slot(page, 0)).not.toHaveClass(/empty/);
    await expect(slot(page, 1)).not.toHaveClass(/empty/);
  });

  test('empty channels are styled as empty', async ({ page }) => {
    await waitForPanel(page);

    for (const i of [2, 3]) {
      await expect(slot(page, i)).toHaveClass(/empty/);
      await expect(slot(page, i).locator('.ams-tray-type')).toHaveText('Empty');
      // The checkerboard swatch, not a colour: the printer reported FFFFFFFF,
      // which is its "no colour" sentinel and not a white spool.
      await expect(slot(page, i).locator('.ams-color')).toHaveClass(/empty/);
      await expect(slot(page, i).locator('.ams-color')).not.toHaveAttribute(
        'style',
        /background-color/,
      );
    }
  });

  test('the active toolhead is the one the printer names', async ({ page }) => {
    await waitForPanel(page);

    // Cross-checked against the API rather than hard-coded: the highlight has to
    // follow toolhead.extruder through the driver, and the stub says extruder0.
    const body: any = await (await page.request.get('/api/printers')).json();
    const u1 = body.printers.find((p: any) => p.id === 'u1');
    expect(u1.active_toolhead).toBe(0);

    await expect(slot(page, 0)).toHaveClass(/active/);
    for (const i of [1, 2, 3]) {
      await expect(slot(page, i)).not.toHaveClass(/active/);
    }
  });

  test('a printer with no filament channels shows no panel', async ({
    page,
  }) => {
    await page.goto('/');
    await waitForFleet(page);
    // The placeholder is in the DOM (so updateCard() always has something to
    // fill) but stays hidden: the Bambu cards must not change.
    const section = page.locator('#printer-p1s .toolhead-section');
    await expect(section).toHaveCount(1);
    await expect(section).not.toBeVisible();
  });

  test('an emptied channel clears on update, and updateCard agrees with renderCard', async ({
    page,
  }) => {
    // Silenced so the driver's 3s poll cannot push the stub's real state back
    // over the injected one mid-assertion.
    await silenceWebSocket(page);
    await waitForPanel(page);

    const both = await page.evaluate(() => {
      const w = window as any;
      const heads = JSON.parse(
        JSON.stringify(w._printerCache['u1'].toolheads),
      );
      // T0's spool is taken out and the printer moves to T1.
      heads[0] = {
        index: 0,
        material: '',
        sub_type: '',
        vendor: '',
        color: '',
        loaded: false,
        channel: 'wait_insert',
        error: '',
      };
      const merged = w.mergeWithCache({
        id: 'u1',
        toolheads: heads,
        active_toolhead: 1,
      });
      w.updateCard(merged);
      // The same status through the initial-render path: if the two helpers
      // ever drift, these two strings stop matching (see K-053).
      const parsed = new DOMParser().parseFromString(
        w.renderCard(merged),
        'text/html',
      );
      return {
        rendered:
          parsed.querySelector('.toolhead-section')?.outerHTML ?? null,
        live:
          document.querySelector('#printer-u1 .toolhead-section')
            ?.outerHTML ?? null,
      };
    });

    expect(both.live).not.toBeNull();
    expect(both.live).toBe(both.rendered);

    // The cleared field actually cleared: mergeWithCache() skips absent and
    // null fields, so this only works because the driver re-sends the whole
    // list every poll.
    await expect(slot(page, 0)).toHaveClass(/empty/);
    await expect(slot(page, 0).locator('.ams-tray-type')).toHaveText('Empty');
    await expect(slot(page, 0).locator('.ams-color')).toHaveClass(/empty/);
    await expect(slot(page, 0)).not.toHaveClass(/active/);
    await expect(slot(page, 1)).toHaveClass(/active/);
    await expect(slot(page, 1).locator('.ams-tray-type')).toHaveText('PETG');
  });

  test('a mid-load channel says Loading and an errored one names its code', async ({
    page,
  }) => {
    await silenceWebSocket(page);
    await waitForPanel(page);

    await page.evaluate(() => {
      const w = window as any;
      const heads = JSON.parse(
        JSON.stringify(w._printerCache['u1'].toolheads),
      );
      // Neither of these states was observable on the live printer without
      // touching it (loading is forbidden by the ticket), so they are injected
      // from the documented shapes: an in-progress feeder state, and a feeder
      // error on a channel with nothing in it.
      heads[1] = { ...heads[1], loaded: false, color: '', channel: 'load_feeding' };
      heads[2] = { ...heads[2], loaded: false, channel: 'wait_insert', error: 'no_filament' };
      w.updateCard(w.mergeWithCache({ id: 'u1', toolheads: heads }));
    });

    await expect(slot(page, 1)).toHaveClass(/loading/);
    await expect(slot(page, 1)).not.toHaveClass(/empty/);
    await expect(slot(page, 1).locator('.ams-tray-type')).toHaveText(
      'Loading\u2026',
    );

    await expect(slot(page, 2)).toHaveClass(/error/);
    await expect(slot(page, 2).locator('.ams-tray-remaining')).toContainText(
      'no_filament',
    );
    // T0 is untouched by all of this and still reads as its loaded spool.
    await expect(slot(page, 0).locator('.ams-tray-type')).toHaveText('PLA');
  });
});
