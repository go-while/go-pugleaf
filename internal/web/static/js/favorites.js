// Favorites (plan web-redesign). Guests keep their favorite groups in localStorage
// ("pugleaf.favorites.v1": a JSON array of group names); this script shows them in the sidebar
// (#pl-guest-favs) and on /favorites, and makes the guest star buttons toggle them. Logged-in
// users get an offer to import a list left in this browser (a real form posting to
// /favorites/import), and /favorites gets drag-and-drop reordering for POST /favorites/reorder.
// Every page works without this script. DOM is built with createElement/textContent only.
(function () {
    'use strict';

    var KEY = 'pugleaf.favorites.v1';
    var DISMISS_KEY = 'pugleaf.favorites.importDismissed';
    var MAX = 200;
    var MAX_LEN = 255;
    var NAME_RE = /^[A-Za-z0-9.+\-_&]+$/;

    function validName(n) {
        return typeof n === 'string' && n.length > 0 && n.length <= MAX_LEN && NAME_RE.test(n);
    }

    // load returns the stored list: valid names only, no repeats, at most MAX.
    function load() {
        var raw = null;
        try { raw = localStorage.getItem(KEY); } catch (e) { return []; }
        if (!raw) {
            return [];
        }
        var parsed;
        try { parsed = JSON.parse(raw); } catch (e) { return []; }
        if (!Array.isArray(parsed)) {
            return [];
        }
        // A Set, not a plain object: names like "__proto__" or "hasOwnProperty" are valid.
        var seen = new Set();
        var list = [];
        for (var i = 0; i < parsed.length && list.length < MAX; i++) {
            var n = parsed[i];
            if (validName(n) && !seen.has(n)) {
                seen.add(n);
                list.push(n);
            }
        }
        return list;
    }
    function save(list) {
        try { localStorage.setItem(KEY, JSON.stringify(list.slice(0, MAX))); } catch (e) { /* storage blocked */ }
    }
    function clearStored() {
        try { localStorage.removeItem(KEY); } catch (e) { /* storage blocked */ }
    }
    function sessionFlag(key, value) {
        try {
            if (value === undefined) {
                return sessionStorage.getItem(key) === '1';
            }
            sessionStorage.setItem(key, value ? '1' : '0');
        } catch (e) { /* storage blocked */ }
        return false;
    }

    // The import marker: set when this tab submits the import banner, so the cleanup on
    // ?fav_imported=1 runs only after an import this browser started, never because a link,
    // bookmark or shared URL carries the parameter.
    var PENDING_KEY = 'pugleaf.favorites.importPending';
    var PENDING_TTL = 5 * 60 * 1000; // ms
    function markImportPending() {
        try { sessionStorage.setItem(PENDING_KEY, String(Date.now())); } catch (e) { /* storage blocked */ }
    }
    // takeImportPending reports whether a fresh marker exists, and deletes it.
    function takeImportPending() {
        var raw = null;
        try {
            raw = sessionStorage.getItem(PENDING_KEY);
            sessionStorage.removeItem(PENDING_KEY);
        } catch (e) { return false; }
        var at = Number(raw);
        if (!raw || !isFinite(at)) {
            return false;
        }
        var age = Date.now() - at;
        return age >= 0 && age <= PENDING_TTL;
    }

    function groupHref(name) {
        return '/groups/' + encodeURIComponent(name);
    }
    function icon(name) {
        var i = document.createElement('i');
        i.className = 'bi bi-' + name;
        i.setAttribute('aria-hidden', 'true');
        return i;
    }
    function text(tag, cls, value) {
        var el = document.createElement(tag);
        if (cls) {
            el.className = cls;
        }
        el.textContent = value;
        return el;
    }
    function clear(el) {
        while (el.firstChild) {
            el.removeChild(el.firstChild);
        }
    }

    // currentGroup is the group of /groups/<name>[/...], or ''.
    function currentGroup() {
        var m = /^\/groups\/([^/]+)/.exec(location.pathname);
        if (!m) {
            return '';
        }
        try { return decodeURIComponent(m[1]); } catch (e) { return ''; }
    }

    var guestSide = document.getElementById('pl-guest-favs');
    var guestSideEmpty = document.getElementById('pl-guest-favs-empty');
    // The reader sidebar always has the favorites heading; without the guest list there, the
    // page belongs to a logged-in user.
    var loggedIn = !guestSide && !!document.getElementById('pl-side-favs');

    // Guest sidebar list
    function renderSidebar(list) {
        if (!guestSide) {
            return;
        }
        var cur = currentGroup();
        clear(guestSide);
        list.forEach(function (name) {
            var li = document.createElement('li');
            var a = document.createElement('a');
            a.href = groupHref(name);
            if (name === cur) {
                a.className = 'active';
                a.setAttribute('aria-current', 'page');
            }
            a.appendChild(icon('star-fill'));
            a.appendChild(text('span', 'pl-side-label', name));
            li.appendChild(a);
            guestSide.appendChild(li);
        });
        guestSide.hidden = list.length === 0;
        if (guestSideEmpty) {
            guestSideEmpty.hidden = list.length > 0;
        }
    }

    // Guest star buttons ([data-pl-fav-toggle], fav_star.html)
    function renderStars(list) {
        document.querySelectorAll('[data-pl-fav-toggle]').forEach(function (btn) {
            var name = btn.getAttribute('data-pl-fav-group');
            if (!validName(name)) {
                return;
            }
            var on = list.indexOf(name) >= 0;
            btn.hidden = false;
            btn.setAttribute('aria-pressed', on ? 'true' : 'false');
            btn.setAttribute('title', on ? 'Remove from favorites' : (list.length >= MAX ? 'Favorites are full' : 'Add to favorites'));
            var i = btn.querySelector('.bi');
            if (i) {
                i.className = 'bi ' + (on ? 'bi-star-fill' : 'bi-star');
            }
            var link = btn.nextElementSibling;
            if (link && link.hasAttribute('data-pl-fav-login')) {
                link.hidden = true;
            }
        });
    }

    // Guest list on /favorites
    var guestPage = document.getElementById('pl-fav-guest-list');
    function renderGuestPage(list) {
        if (!guestPage) {
            return;
        }
        var nojs = document.getElementById('pl-fav-guest-nojs');
        var empty = document.getElementById('pl-fav-guest-empty');
        if (nojs) {
            nojs.hidden = true;
        }
        clear(guestPage);
        list.forEach(function (name, idx) {
            var li = document.createElement('li');
            li.className = 'd-flex align-items-center gap-2';
            var a = document.createElement('a');
            a.href = groupHref(name);
            a.className = 'flex-grow-1 text-truncate';
            a.textContent = name;
            li.appendChild(a);
            var tools = document.createElement('div');
            tools.className = 'pl-toolbar';
            tools.appendChild(guestButton('arrow-up', 'Move ' + name + ' up', idx === 0, function () { move(name, -1); }));
            tools.appendChild(guestButton('arrow-down', 'Move ' + name + ' down', idx === list.length - 1, function () { move(name, 1); }));
            var rm = guestButton('trash', 'Remove ' + name, false, function () { toggle(name); });
            rm.className += ' pl-btn-danger';
            tools.appendChild(rm);
            li.appendChild(tools);
            guestPage.appendChild(li);
        });
        guestPage.hidden = list.length === 0;
        if (empty) {
            empty.hidden = list.length > 0;
        }
    }
    function guestButton(iconName, label, disabled, onClick) {
        var b = document.createElement('button');
        b.type = 'button';
        b.className = 'pl-btn pl-btn-sm';
        b.title = label;
        b.disabled = disabled;
        b.appendChild(icon(iconName));
        b.appendChild(text('span', 'visually-hidden', label));
        b.addEventListener('click', onClick);
        return b;
    }

    function renderAll() {
        var list = load();
        renderSidebar(list);
        renderStars(list);
        renderGuestPage(list);
    }

    function toggle(name) {
        var list = load();
        var at = list.indexOf(name);
        if (at >= 0) {
            list.splice(at, 1);
        } else if (list.length < MAX) {
            list.push(name);
        } else {
            return;
        }
        save(list);
        renderAll();
    }
    function move(name, delta) {
        var list = load();
        var from = list.indexOf(name);
        var to = from + delta;
        if (from < 0 || to < 0 || to >= list.length) {
            return;
        }
        list.splice(from, 1);
        list.splice(to, 0, name);
        save(list);
        renderAll();
    }

    // serverNames returns the names of the logged-in user's favorites shown on this page: the
    // sidebar list (#pl-user-favs) and, on /favorites, the table rows, as a Set.
    function serverNames() {
        var names = new Set();
        document.querySelectorAll('#pl-user-favs .pl-side-label').forEach(function (el) {
            names.add(el.textContent);
        });
        document.querySelectorAll('tr[data-pl-fav-row]').forEach(function (tr) {
            var n = tr.getAttribute('data-pl-fav-group');
            if (n) {
                names.add(n);
            }
        });
        return names;
    }

    // afterImport runs on the page an import redirected to (?fav_imported=1 and a fresh import
    // marker, see takeImportPending). It drops from the
    // browser's list only the names that are now in the user's server list and keeps the rest,
    // so names the import could not take (list full, unknown or inactive groups) are not lost.
    // It returns the names kept.
    function afterImport() {
        var have = serverNames();
        var rest = load().filter(function (n) {
            return !have.has(n);
        });
        if (rest.length === 0) {
            clearStored();
        } else {
            save(rest);
        }
        return rest;
    }

    // Logged in: offer to import the list this browser still holds. full (?fav=full): the
    // server list has no room, so say that plainly instead of offering an import that cannot fit.
    function importBanner(list, full) {
        var main = document.getElementById('main');
        if (!main || list.length === 0 || (!full && sessionFlag(DISMISS_KEY))) {
            return;
        }
        var box = document.createElement('section');
        box.className = 'pl-panel';
        box.setAttribute('aria-label', 'Import favorites');
        var form = document.createElement('form');
        form.method = 'post';
        form.action = '/favorites/import';
        form.className = 'pl-panel-body pl-toolbar';
        form.addEventListener('submit', markImportPending);
        list.forEach(function (name) {
            var h = document.createElement('input');
            h.type = 'hidden';
            h.name = 'groups';
            h.value = name;
            form.appendChild(h);
        });
        var ret = document.createElement('input');
        ret.type = 'hidden';
        ret.name = 'return';
        ret.value = location.pathname + location.search;
        form.appendChild(ret);
        form.appendChild(icon('star'));
        var count = list.length === 1 ? '1 favorite group' : list.length + ' favorite groups';
        if (full) {
            form.appendChild(text('span', 'flex-grow-1', 'Your favorites list is full: ' + count +
                ' saved in this browser did not fit. Remove some favorites to import the rest later.'));
        } else {
            form.appendChild(text('span', 'flex-grow-1', count + (list.length === 1 ? ' is' : ' are') +
                ' saved in this browser. Import into your account?'));
            var submit = document.createElement('button');
            submit.type = 'submit';
            submit.className = 'pl-btn pl-btn-sm pl-btn-primary';
            submit.textContent = 'Import';
            form.appendChild(submit);
        }
        var later = document.createElement('button');
        later.type = 'button';
        later.className = 'pl-btn pl-btn-sm';
        later.textContent = 'Not now';
        later.addEventListener('click', function () {
            sessionFlag(DISMISS_KEY, true);
            box.remove();
        });
        form.appendChild(later);
        var forget = document.createElement('button');
        forget.type = 'button';
        forget.className = 'pl-btn pl-btn-sm pl-btn-danger';
        forget.textContent = 'Forget them';
        forget.addEventListener('click', function () {
            clearStored();
            box.remove();
        });
        form.appendChild(forget);
        box.appendChild(form);
        main.insertBefore(box, main.firstChild);
    }

    // Logged in, /favorites: drag rows to reorder, then "Save order" posts the names.
    function dragReorder() {
        var table = document.getElementById('pl-fav-table');
        var form = document.getElementById('pl-fav-reorder');
        var field = document.getElementById('pl-fav-order');
        if (!table || !form || !field || !table.tBodies.length) {
            return;
        }
        var body = table.tBodies[0];
        var dragged = null;
        function rows() {
            return Array.prototype.slice.call(body.querySelectorAll('tr[data-pl-fav-row]'));
        }
        rows().forEach(function (tr) {
            tr.draggable = true;
        });
        body.addEventListener('dragstart', function (ev) {
            var tr = ev.target.closest ? ev.target.closest('tr[data-pl-fav-row]') : null;
            if (!tr) {
                return;
            }
            dragged = tr;
            tr.classList.add('opacity-50');
            if (ev.dataTransfer) {
                ev.dataTransfer.effectAllowed = 'move';
                ev.dataTransfer.setData('text/plain', tr.getAttribute('data-pl-fav-group') || '');
            }
        });
        body.addEventListener('dragover', function (ev) {
            if (!dragged) {
                return;
            }
            var tr = ev.target.closest ? ev.target.closest('tr[data-pl-fav-row]') : null;
            ev.preventDefault();
            if (!tr || tr === dragged) {
                return;
            }
            var box = tr.getBoundingClientRect();
            var after = ev.clientY > box.top + box.height / 2;
            body.insertBefore(dragged, after ? tr.nextSibling : tr);
        });
        body.addEventListener('drop', function (ev) {
            if (dragged) {
                ev.preventDefault();
            }
        });
        body.addEventListener('dragend', function () {
            if (!dragged) {
                return;
            }
            dragged.classList.remove('opacity-50');
            dragged = null;
            var names = rows().map(function (tr) { return tr.getAttribute('data-pl-fav-group'); }).filter(validName);
            field.value = names.join(',');
            form.hidden = false;
        });
    }

    var params = new URLSearchParams(location.search);
    if (loggedIn) {
        var full = params.get('fav') === 'full';
        // Clean up only after an import this tab submitted (fresh marker); a ?fav_imported=1
        // without one is treated like any other page and removes nothing.
        if (params.get('fav_imported') === '1' && takeImportPending()) {
            var rest = afterImport();
            if (full) {
                importBanner(rest, true);
            } else if (rest.length > 0) {
                // The import had room, so the server refused these (unknown or inactive groups):
                // keep them, but do not offer them again in this browser session.
                sessionFlag(DISMISS_KEY, true);
            }
        } else {
            importBanner(load(), full);
        }
        dragReorder();
    } else {
        renderAll();
        document.addEventListener('click', function (ev) {
            var btn = ev.target.closest ? ev.target.closest('[data-pl-fav-toggle]') : null;
            if (!btn) {
                return;
            }
            var name = btn.getAttribute('data-pl-fav-group');
            if (validName(name)) {
                ev.preventDefault();
                toggle(name);
            }
        });
        // Keep tabs in step when another tab changes the list.
        window.addEventListener('storage', function (ev) {
            if (ev.key === KEY || ev.key === null) {
                renderAll();
            }
        });
    }
})();
