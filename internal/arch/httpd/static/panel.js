// The admin panel works without this script; it adds the conveniences: unsaved changes, checks in place, copying.
(() => {
    const $$ = (selector, root = document) => [...root.querySelectorAll(selector)];

    // A notice is shown once, not again on reload
    if (new URLSearchParams(location.search).has('saved')) {
        const url = new URL(location.href);
        url.searchParams.delete('saved');
        history.replaceState(null, '', url);
    }

    // Asks before anything that can't be taken back
    const confirmed = new WeakSet();
    const ask = button => {
        const box = document.createElement('dialog');
        box.innerHTML = '<h2></h2><p></p><div class="actions"><button class="btn" value="no">Cancel</button><button class="btn danger" value="yes"></button></div>';
        box.querySelector('h2').textContent = button.dataset.confirm;
        box.querySelector('p').textContent = button.dataset.detail || '';
        box.querySelector('[value=yes]').textContent = button.textContent.trim();
        $$('button', box).forEach(b => b.addEventListener('click', () => box.close(b.value)));
        box.addEventListener('close', () => {
            box.remove();
            if (box.returnValue === 'yes') {
                confirmed.add(button);
                button.click();
            }
        });
        document.body.append(box);
        box.showModal();
    };
    document.addEventListener('click', e => {
        const button = e.target.closest('[data-confirm]');
        if (button && !confirmed.delete(button)) {
            e.preventDefault();
            e.stopImmediatePropagation();
            ask(button);
        }
    }, true);

    // Forms with a save bar: it shows up with the first change and says how many there are
    let leaving = false;
    const dirty = new Set();
    $$('form[data-track]').forEach(form => {
        const bar = form.querySelector('.savebar'), text = bar.querySelector('span');
        const fields = $$('input:not([type=hidden]), select', form);
        const value = f => f.type === 'checkbox' ? String(f.checked) : f.value;
        const start = new Map(fields.map(f => [f, value(f)]));
        const draft = form.dataset.track === 'draft'; // shown with values that are not saved yet
        const update = () => {
            const n = fields.filter(f => value(f) !== start.get(f)).length;
            bar.hidden = !n && !draft;
            text.textContent = draft ? 'Not saved yet' : n === 1 ? '1 unsaved change' : n + ' unsaved changes';
            bar.hidden ? dirty.delete(form) : dirty.add(form);
        };
        form.addEventListener('input', update);
        form.addEventListener('change', update);
        form.addEventListener('submit', () => { leaving = true; });
        bar.querySelector('[data-discard]').addEventListener('click', () => { leaving = true; location.href = form.dataset.home; });
        update();
    });
    addEventListener('beforeunload', e => { if (dirty.size && !leaving) e.preventDefault(); });
    addEventListener('pageshow', () => { leaving = false; });

    // Check buttons answer next to the form, so a key just typed stays in it
    $$('[data-check]').forEach(button => button.addEventListener('click', async e => {
        const form = button.form;
        e.preventDefault();
        if (!form.reportValidity()) return;
        const place = form.querySelector('.result'), label = button.textContent;
        button.disabled = true;
        button.textContent = 'Checking';
        let flash, filled;
        try {
            const answer = await fetch(button.formAction, { method: 'POST', body: new URLSearchParams(new FormData(form)) });
            if (new URL(answer.url).pathname === '/login') {
                location.reload();
                return;
            }
            const page = new DOMParser().parseFromString(await answer.text(), 'text/html');
            filled = form.dataset.key && page.querySelector(`form[data-key="${CSS.escape(form.dataset.key)}"]`);
            flash = (filled || page).querySelector('.flash') || page.querySelector('.flash');
        } catch { /* no connection */ }
        if (!flash) {
            flash = document.createElement('div');
            flash.className = 'flash error';
            flash.textContent = 'The panel did not answer, please try again.';
        }
        // A look-up answers with the same form filled in
        if (filled) $$('[inputmode=decimal]', filled).forEach(f => { form.elements[f.name].value = f.value; });
        flash.setAttribute('role', 'status');
        place.replaceChildren(flash);
        button.disabled = false;
        button.textContent = label;
    }));

    $$('[data-copy]').forEach(button => button.addEventListener('click', async () => {
        const input = button.closest('.inline').querySelector('input');
        input.select();
        try {
            await navigator.clipboard.writeText(input.value);
        } catch { // plain http
            document.execCommand('copy');
        }
        button.textContent = 'Copied';
        setTimeout(() => { button.textContent = 'Copy'; }, 1500);
    }));

    // Roles: a changed one is outlined and can go back to its default
    $$('.role[data-role]').forEach(row => {
        const fields = $$('input, select', row), reset = row.querySelector('[data-reset]');
        const provider = fields[0], routing = row.querySelector('[data-routing]');
        const empty = f => f.disabled || (f.type === 'checkbox' ? !f.checked : f.value === '' || (f === provider && f.value === '0'));
        const update = () => {
            if (routing) {
                routing.hidden = !provider.selectedOptions[0]?.hasAttribute('data-openrouter');
                $$('input, select', routing).forEach(f => { f.disabled = routing.hidden; });
            }
            fields.forEach(f => f.classList.toggle('set', !empty(f)));
            const gone = fields.every(empty);
            reset.style.visibility = gone ? 'hidden' : '';
            reset.classList.toggle('gone', gone);
        };
        row.addEventListener('input', update);
        row.addEventListener('change', update);
        reset.addEventListener('click', () => {
            fields.forEach(f => {
                if (f.type === 'checkbox') f.checked = false;
                else f.value = f === provider ? '0' : '';
            });
            if (routing) routing.open = false;
            fields[0].dispatchEvent(new Event('change', { bubbles: true }));
        });
        update();
    });

    // Provider forms: what a known API needs, filled in
    $$('form.api').forEach(form => {
        const { name, kind, base_url: url, key } = form.elements;
        const update = () => {
            $$('[data-api]', form).forEach(el => { el.hidden = kind.value === 'chatgpt'; });
            url.required = kind.value === 'openai';
            url.placeholder = url.required ? 'https://api.openai.com/v1' : 'Leave empty';
        };
        kind.addEventListener('change', update);
        update();
        $$('[data-preset]', form).forEach(button => button.addEventListener('click', () => {
            [kind.value, url.value] = [button.dataset.preset, button.dataset.url];
            name.value = button.textContent.trim();
            update();
            (key.closest('[hidden]') ? name : key).focus();
        }));
    });

    // A ChatGPT login finishes on another site: look for it, and reload once nothing is waiting
    if (document.querySelector('[data-waiting]')) {
        const look = setInterval(async () => {
            try {
                const answer = await fetch('/panel/ai');
                const page = new DOMParser().parseFromString(await answer.text(), 'text/html');
                if (!answer.ok || page.querySelector('[data-waiting]')) return;
                clearInterval(look);
                location.reload();
            } catch { /* no connection, the next look may do */ }
        }, 4000);
    }

    // Prices: tokens or minutes, the filter applies at once, several can be deleted together
    $$('form.one-price').forEach(form => {
        const unit = form.querySelector('select[name$=_unit]');
        if (!unit) return;
        const update = () => $$('[data-unit]', form).forEach(el => { el.hidden = el.dataset.unit !== unit.value; });
        unit.addEventListener('change', update);
        update();
    });
    $$('form[data-auto]').forEach(form => {
        $$('select, [type=date]', form).forEach(f => f.addEventListener('change', () => {
            // A date is being typed digit by digit, a year like 0002 is not one yet
            if (f.type !== 'date' || !f.value || f.value > '2000') form.requestSubmit();
        }));
        $$('[data-nojs]', form).forEach(b => { b.hidden = true; });
        form.addEventListener('submit', () => $$('input, select', form).forEach(f => { f.disabled = !f.value; }));
        addEventListener('pageshow', () => $$('input, select', form).forEach(f => { f.disabled = false; }));
    });
    const bulk = document.querySelector('[data-bulk]');
    if (bulk) {
        const all = document.querySelector('[data-all]'), boxes = $$('input[name=price][type=checkbox]');
        const update = () => {
            const n = boxes.filter(b => b.checked).length;
            bulk.hidden = !n;
            bulk.textContent = 'Delete ' + n;
            bulk.dataset.confirm = n === 1 ? 'Delete 1 price?' : `Delete ${n} prices?`;
            all.checked = n === boxes.length;
            all.indeterminate = n > 0 && n < boxes.length;
        };
        all.addEventListener('change', () => { boxes.forEach(b => { b.checked = all.checked; }); update(); });
        boxes.forEach(b => b.addEventListener('change', update));
        update();
    }
    document.querySelector('.result .flash')?.scrollIntoView({ block: 'center' });
    $$('details.adding [data-close]').forEach(button => button.addEventListener('click', () => { button.closest('details').open = false; }));

    // Check-ins: the plan in words while it is being changed
    const plan = document.querySelector('form.plan');
    if (plan) {
        const time = h => String(h).padStart(2, '0') + ':00';
        const update = () => {
            const hours = $$('[name=hour]:checked', plan).map(i => Number(i.value));
            const quiet = hours[Math.floor(hours.length / 2)];
            plan.querySelector('[data-hours]').textContent = hours.length ? hours.map(time).join(', ') : 'No check-ins';
            $$('[data-quiet]', plan).forEach(el => { el.textContent = hours.length ? time(quiet) : 'no hour'; });
            plan.querySelector('[data-threshold]').textContent = Math.round(plan.elements.threshold.value * 100) + '%';
            plan.querySelector('[data-gate]').hidden = !plan.elements.gate.checked;
        };
        plan.addEventListener('input', update);
        update();
    }
})();
