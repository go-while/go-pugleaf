// go-pugleaf reader (plan web-redesign, reader-list and reader-article slices): keyboard
// navigation of the thread list (a treegrid with a roving tabindex: arrows, Home/End, Enter,
// n/p), the article pane (selecting a row, or a navigation button of the pane, loads
// ?pane=article and pushes the article URL), list navigation without a page reload for
// twisties, sorts, views and pages (?pane=list), popstate restoring both panes, and the
// sidebar's newsgroup tree (/nav/tree). Every page works without it: rows, twisties, column
// headers, view switch, pager and the article navigation are plain links.
//
// HTML from the server is inserted only by swapFragment(), and only fragments fetched from this
// origin, which html/template has escaped. Everything else uses textContent and DOM calls.
(function () {
    'use strict';

    var GRID = '[data-pl-treegrid]';
    // List-state parameters of a reader URL (ListState in threadview.go).
    var STATE_KEYS = ['view', 'sort', 'order', 'page', 'cursor', 'cdate', 'open', 'expand'];
    var NARROW = '(max-width: 767.98px)';

    // swapFragment replaces target with the element of html whose id is id (the first element
    // when id is empty) and returns it, or null when there is none.
    function swapFragment(target, html, id) {
        if (!target || !target.parentNode) {
            return null;
        }
        var tpl = document.createElement('template');
        tpl.innerHTML = html;
        var next = id ? tpl.content.getElementById(id) : tpl.content.firstElementChild;
        if (!next) {
            return null;
        }
        target.parentNode.replaceChild(next, target);
        return next;
    }

    // fragmentURL returns href with ?pane=<pane> and without its hash, or null when href leaves
    // this origin.
    function fragmentURL(href, pane) {
        var u;
        try {
            u = new URL(href, window.location.href);
        } catch (e) {
            return null;
        }
        if (u.origin !== window.location.origin) {
            return null;
        }
        u.hash = '';
        u.searchParams.set('pane', pane);
        return u;
    }

    // pageURL returns href without its hash and without ?pane=, for the address bar.
    function pageURL(href) {
        var u = new URL(href, window.location.href);
        u.hash = '';
        u.searchParams.delete('pane');
        return u.pathname + u.search;
    }

    // fetchFragment fetches the same-origin fragment u (signal: an optional AbortSignal).
    function fetchFragment(u, signal) {
        return window.fetch(u.toString(), {
            credentials: 'same-origin',
            redirect: 'follow',
            headers: { 'Accept': 'text/html' },
            signal: signal
        }).then(function (res) {
            if (!res.ok) {
                throw new Error('HTTP ' + res.status);
            }
            var landed = new URL(res.url || u.toString(), window.location.href);
            if (landed.origin !== window.location.origin) {
                throw new Error('cross-origin response');
            }
            return res.text();
        });
    }

    function plainClick(ev) {
        return ev.button === 0 && !ev.metaKey && !ev.ctrlKey && !ev.shiftKey && !ev.altKey;
    }

    function isTyping(el) {
        if (!el) {
            return false;
        }
        var tag = el.tagName;
        return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable;
    }

    // Treegrid ------------------------------------------------------------------------------

    function grid() {
        return document.querySelector(GRID);
    }

    function level(row) {
        return parseInt(row.getAttribute('aria-level') || '1', 10) || 1;
    }

    function shownRows(g) {
        var out = [];
        g.querySelectorAll('tbody tr[role="row"]').forEach(function (r) {
            if (!r.hidden) {
                out.push(r);
            }
        });
        return out;
    }

    // initGrid makes the grid one tab stop: its links leave the tab order and one row (the
    // selected one, the focused one, or the first) carries tabindex 0.
    function initGrid() {
        var g = grid();
        if (!g) {
            return;
        }
        g.querySelectorAll('tbody a').forEach(function (a) {
            a.setAttribute('tabindex', '-1');
        });
        var rows = shownRows(g);
        var current = g.querySelector('tbody tr[role="row"][tabindex="0"]') ||
            g.querySelector('tbody tr.is-selected') || rows[0];
        rows.forEach(function (r) {
            r.setAttribute('tabindex', r === current ? '0' : '-1');
        });
    }

    function focusRow(row) {
        var g = grid();
        if (!g || !row) {
            return;
        }
        g.querySelectorAll('tbody tr[tabindex="0"]').forEach(function (r) {
            if (r !== row) {
                r.setAttribute('tabindex', '-1');
            }
        });
        row.setAttribute('tabindex', '0');
        row.focus();
    }

    function rowAt(row, delta) {
        var g = grid();
        if (!g) {
            return null;
        }
        var rows = shownRows(g);
        var i = rows.indexOf(row);
        if (i < 0) {
            return rows[0] || null;
        }
        return rows[Math.min(Math.max(i + delta, 0), rows.length - 1)] || null;
    }

    function parentRow(row) {
        var lv = level(row);
        if (lv <= 1) {
            return null;
        }
        for (var r = row.previousElementSibling; r; r = r.previousElementSibling) {
            if (r.getAttribute('role') === 'row' && level(r) === lv - 1) {
                return r;
            }
        }
        return null;
    }

    // descendants returns the rows below row in its tbody with a deeper level.
    function descendants(row) {
        var out = [];
        var lv = level(row);
        for (var r = row.nextElementSibling; r; r = r.nextElementSibling) {
            if (r.classList.contains('pl-row-note')) {
                continue;
            }
            if (level(r) <= lv) {
                break;
            }
            out.push(r);
        }
        return out;
    }

    function subjectLink(row) {
        return row ? row.querySelector('a.pl-subject') : null;
    }

    // openRow shows the article of row in the article pane, or follows the link of a note row
    // ("open the thread view").
    function openRow(row) {
        var art = subjectLink(row);
        if (art) {
            loadArticle(art.href, true);
            return;
        }
        var a = row ? row.querySelector('td a:not([data-pl-twisty])') : null;
        if (a) {
            window.location.assign(a.href);
        }
    }

    // markSelected marks the row of article num (id="article-N") as the selected one and makes
    // it the grid's tab stop, without moving the focus.
    function markSelected(num) {
        var g = grid();
        if (!g) {
            return;
        }
        var row = num ? document.getElementById('article-' + num) : null;
        if (row && !g.contains(row)) {
            row = null;
        }
        g.querySelectorAll('tbody tr.is-selected').forEach(function (r) {
            if (r !== row) {
                r.classList.remove('is-selected');
                r.removeAttribute('aria-selected');
            }
        });
        if (!row) {
            return;
        }
        row.classList.add('is-selected');
        row.setAttribute('aria-selected', 'true');
        if (row.getAttribute('tabindex') !== '0' && !g.contains(document.activeElement)) {
            g.querySelectorAll('tbody tr[tabindex="0"]').forEach(function (r) {
                r.setAttribute('tabindex', '-1');
            });
            row.setAttribute('tabindex', '0');
        }
    }

    // Local collapse of a reply with replies: the rows are already loaded, only hidden.
    function setLocalExpanded(row, open) {
        row.setAttribute('aria-expanded', open ? 'true' : 'false');
        var tw = row.querySelector('[data-pl-twisty-local]');
        if (tw) {
            tw.classList.toggle('is-open', open);
        }
        descendants(row).forEach(function (r) {
            r.hidden = !open;
            if (open && r.hasAttribute('aria-expanded')) {
                r.setAttribute('aria-expanded', 'true');
                var t = r.querySelector('[data-pl-twisty-local]');
                if (t) {
                    t.classList.add('is-open');
                }
            }
        });
    }

    // toggleThread follows a root row's twisty link (expand or collapse) as list navigation:
    // the whole list pane is loaded for the twisty's URL, so the list, its links and the address
    // bar always show the same state, with the same row budget as a reload.
    function toggleThread(link) {
        var row = link.closest('tr');
        var hadFocus = !!row && (document.activeElement === row || row.contains(document.activeElement));
        loadList(listNavTarget(link.href), true, hadFocus && row.id ? row.id : '');
    }

    function expand(row) {
        if (row.getAttribute('aria-expanded') !== 'false') {
            return false;
        }
        var tw = row.querySelector('a[data-pl-twisty]');
        if (tw) {
            toggleThread(tw);
        } else {
            setLocalExpanded(row, true);
        }
        return true;
    }

    function collapse(row) {
        if (row.getAttribute('aria-expanded') !== 'true') {
            return false;
        }
        var tw = row.querySelector('a[data-pl-twisty]');
        if (tw) {
            toggleThread(tw);
        } else {
            setLocalExpanded(row, false);
        }
        return true;
    }

    function onGridKey(ev, row) {
        var next = null;
        switch (ev.key) {
        case 'ArrowDown':
            next = rowAt(row, 1);
            break;
        case 'ArrowUp':
            next = rowAt(row, -1);
            break;
        case 'PageDown':
            next = rowAt(row, 10);
            break;
        case 'PageUp':
            next = rowAt(row, -10);
            break;
        case 'Home':
            next = rowAt(row, -1e9);
            break;
        case 'End':
            next = rowAt(row, 1e9);
            break;
        case 'ArrowRight':
            if (!expand(row) && row.getAttribute('aria-expanded') === 'true') {
                next = rowAt(row, 1);
            }
            break;
        case 'ArrowLeft':
            if (!collapse(row)) {
                next = parentRow(row);
            }
            break;
        case 'Enter':
            openRow(row);
            break;
        default:
            return;
        }
        ev.preventDefault();
        if (next) {
            focusRow(next);
        }
    }

    // n / p: the next / previous article of the list, from the focused or selected row.
    function onArticleKey(ev) {
        var g = grid();
        if (!g) {
            return;
        }
        var delta = ev.key === 'n' ? 1 : -1;
        var from = g.querySelector('tbody tr[tabindex="0"]') || g.querySelector('tbody tr.is-selected');
        var rows = shownRows(g);
        var i = from ? rows.indexOf(from) : (delta > 0 ? -1 : rows.length);
        for (i += delta; i >= 0 && i < rows.length; i += delta) {
            if (subjectLink(rows[i])) {
                ev.preventDefault();
                focusRow(rows[i]);
                openRow(rows[i]);
                return;
            }
        }
    }

    document.addEventListener('keydown', function (ev) {
        if (ev.defaultPrevented || ev.ctrlKey || ev.metaKey || ev.altKey) {
            return;
        }
        var row = ev.target.closest ? ev.target.closest(GRID + ' tbody tr[role="row"]') : null;
        if (row) {
            onGridKey(ev, row);
            if (ev.defaultPrevented) {
                return;
            }
        }
        if ((ev.key === 'n' || ev.key === 'p') && !isTyping(ev.target)) {
            onArticleKey(ev);
        }
    });

    // Article pane ------------------------------------------------------------------------

    // The address bar's path and query as the panes show them (a change of the hash alone,
    // e.g. the mobile "Back to list" link, is no navigation of the panes).
    var shownURL = window.location.pathname + window.location.search;

    function readerEl() {
        return document.querySelector('[data-pl-reader]');
    }

    // shownArticle returns the article element of the article pane, or null (group summary).
    function shownArticle() {
        var el = document.getElementById('pl-article');
        return el && el.classList.contains('pl-article-view') ? el : null;
    }

    // isArticlePath reports whether path is an article URL of the reader.
    function isArticlePath(path) {
        return /^\/groups\/[^/]+\/(articles\/\d+|message\/[^/]+)$/.test(path);
    }

    // afterArticleSwap brings the page in line with the article pane el: the reader's layout
    // class (narrow screens put the article first), the document title, the selected row.
    function afterArticleSwap(el) {
        var reader = readerEl();
        var isArticle = el.classList.contains('pl-article-view');
        if (reader) {
            reader.classList.toggle('pl-reader-article', isArticle);
        }
        var title = el.getAttribute('data-pl-title');
        if (!title) {
            var h = reader ? reader.querySelector('.pl-reader-title h1') : null;
            title = h ? h.textContent : '';
        }
        if (title) {
            document.title = title + ' · go-pugleaf';
        }
        markSelected(isArticle ? el.getAttribute('data-pl-num') : '');
        var pane = document.getElementById('pl-article-pane');
        if (pane) {
            pane.scrollTop = 0;
        }
    }

    // Article loads are numbered like list loads: only the latest one may change the pane, the
    // address bar or fall back to a full page load. Starting one aborts the one before it.
    var articleGen = 0;
    var articleAbort = null;

    // loadArticle replaces the article pane with the one of href (?pane=article) and pushes href
    // when push is set. When it fails it loads href as a page, unless a newer load has started
    // meanwhile (then the result, success or failure, is dropped).
    function loadArticle(href, push) {
        var el = document.getElementById('pl-article');
        var u = fragmentURL(href, 'article');
        if (!el || !u) {
            window.location.assign(href);
            return;
        }
        var gen = ++articleGen;
        if (articleAbort) {
            articleAbort.abort();
        }
        var ctrl = window.AbortController ? new window.AbortController() : null;
        articleAbort = ctrl;
        el.setAttribute('aria-busy', 'true');
        fetchFragment(u, ctrl ? ctrl.signal : undefined).then(function (html) {
            if (gen !== articleGen) {
                return;
            }
            var next = swapFragment(document.getElementById('pl-article'), html, 'pl-article');
            if (!next) {
                throw new Error('article pane not in the response');
            }
            afterArticleSwap(next);
            if (push) {
                shownURL = pageURL(href);
                history.pushState({ pl: 'article' }, '', shownURL);
            }
            if (next.classList.contains('pl-article-view') && window.matchMedia && window.matchMedia(NARROW).matches) {
                next.scrollIntoView();
            }
        }).catch(function () {
            if (gen !== articleGen) {
                return; // stale or aborted: a newer load owns the pane
            }
            window.location.assign(href);
        }).then(function () {
            if (gen === articleGen) {
                articleAbort = null;
            }
        });
    }

    // hasListState reports whether the query q carries a list state.
    function hasListState(q) {
        return STATE_KEYS.some(function (k) {
            return !!q.get(k);
        });
    }

    // listNavTarget returns the URL a list navigation (sort, view, pager, twisty, back to the
    // list) loads. While the article pane shows an article, a link to the group's list becomes
    // the article URL with that list state, so the article stays and the address bar names
    // both panes; a bare list link names the group's default view explicitly (a bare article
    // URL is a deep link with a list of its own).
    function listNavTarget(href) {
        var art = shownArticle();
        var artHref = art ? art.getAttribute('data-pl-href') : '';
        if (!artHref) {
            return href;
        }
        var u, a;
        try {
            u = new URL(href, window.location.href);
            a = new URL(artHref, window.location.href);
        } catch (e) {
            return href;
        }
        var groupPath = a.pathname.replace(/\/articles\/\d+$/, '');
        if (u.origin !== window.location.origin || a.origin !== window.location.origin || groupPath === a.pathname || u.pathname !== groupPath) {
            return href;
        }
        var q = new URLSearchParams(u.search);
        q.delete('pane');
        if (!hasListState(q)) {
            var reader = readerEl();
            var dv = reader ? reader.getAttribute('data-pl-default-view') : '';
            if (dv) {
                q.set('view', dv);
            }
        }
        a.search = q.toString();
        a.hash = u.hash;
        return a.toString();
    }

    // listKey is the list state the list pane shows, as its rows link it (ListState.Query,
    // normalized by the server), or null when it has no article row.
    function listKey() {
        var g = grid();
        var a = g ? g.querySelector('tbody a.pl-subject') : null;
        if (!a) {
            return null;
        }
        return new URL(a.href, window.location.href).search;
    }

    // List navigation: sort, view, pager, expand all, back to the list --------------------

    // List navigations are numbered: only the latest one may change the list, the address bar
    // or fall back to a full page load. Starting a navigation aborts the one before it.
    var listGen = 0;
    var listAbort = null;

    // loadList replaces the list pane with the one of href (?pane=list), pushes href when push
    // is set and focuses the row with id focusId when it is given and still there. When it
    // fails it loads href as a page, unless a newer navigation has started meanwhile (then the
    // result, success or failure, is dropped).
    function loadList(href, push, focusId) {
        var list = document.getElementById('pl-list');
        var u = fragmentURL(href, 'list');
        if (!list || !u) {
            window.location.assign(href);
            return;
        }
        var gen = ++listGen;
        if (listAbort) {
            listAbort.abort();
        }
        var ctrl = window.AbortController ? new window.AbortController() : null;
        listAbort = ctrl;
        list.setAttribute('aria-busy', 'true');
        fetchFragment(u, ctrl ? ctrl.signal : undefined).then(function (html) {
            if (gen !== listGen) {
                return;
            }
            if (!swapFragment(document.getElementById('pl-list'), html, 'pl-list')) {
                throw new Error('list not in the response');
            }
            initGrid();
            var focus = focusId ? document.getElementById(focusId) : null;
            if (focus) {
                focusRow(focus);
            }
            if (push) {
                shownURL = pageURL(href);
                history.pushState({ pl: 'list' }, '', shownURL);
            }
        }).catch(function () {
            if (gen !== listGen) {
                return; // stale or aborted: a newer navigation owns the list
            }
            window.location.assign(href);
        }).then(function () {
            if (gen === listGen) {
                listAbort = null;
            }
        });
    }

    document.addEventListener('click', function (ev) {
        if (!plainClick(ev)) {
            return;
        }
        var t = ev.target;
        var twisty = t.closest('a[data-pl-twisty]');
        if (twisty) {
            ev.preventDefault();
            toggleThread(twisty);
            return;
        }
        var local = t.closest('[data-pl-twisty-local]');
        if (local) {
            var lrow = local.closest('tr');
            if (lrow) {
                setLocalExpanded(lrow, lrow.getAttribute('aria-expanded') !== 'true');
            }
            return;
        }
        var nav = t.closest('a[data-pl-list-nav]');
        if (nav) {
            ev.preventDefault();
            loadList(listNavTarget(nav.href), true);
            return;
        }
        var artNav = t.closest('a[data-pl-article-nav]');
        if (artNav && document.getElementById('pl-article')) {
            ev.preventDefault();
            loadArticle(artNav.href, true);
            return;
        }
        var row = t.closest(GRID + ' tbody tr[role="row"]');
        if (!row) {
            return;
        }
        var link = t.closest('a');
        if (link && !link.classList.contains('pl-subject')) {
            return; // a note row's link: a page of its own
        }
        if (subjectLink(row) && document.getElementById('pl-article')) {
            ev.preventDefault();
            focusRow(row);
            openRow(row);
        } else if (!link) {
            focusRow(row);
        }
    });

    if (document.getElementById('pl-list') && window.history && history.replaceState) {
        history.replaceState({ pl: 'list' }, '');
        // Back/forward: the list pane reloads when the list state of the URL differs from the
        // one it shows (or the URL is no article URL), the article pane whenever it is an
        // article URL or an article is shown. A change of the hash alone is ignored.
        window.addEventListener('popstate', function () {
            var href = window.location.href;
            var now = window.location.pathname + window.location.search;
            if (now === shownURL) {
                return;
            }
            shownURL = now;
            if (isArticlePath(window.location.pathname)) {
                if (listKey() !== window.location.search) {
                    loadList(href, false);
                }
                loadArticle(href, false);
                return;
            }
            loadList(href, false);
            if (shownArticle()) {
                loadArticle(href, false);
            }
        });
    }

    // Sidebar newsgroup tree ------------------------------------------------------------------

    // navPath returns the hierarchy path of a sidebar entry: data-pl-navtree-path, or the path
    // of a /hierarchy/a/b link.
    function navPath(li) {
        var p = li.getAttribute('data-pl-navtree-path');
        if (p) {
            return p;
        }
        var a = li.querySelector(':scope > a');
        if (!a) {
            return '';
        }
        var u;
        try {
            u = new URL(a.getAttribute('href') || '', window.location.href);
        } catch (e) {
            return '';
        }
        if (u.origin !== window.location.origin || u.pathname.indexOf('/hierarchy/') !== 0) {
            return '';
        }
        try {
            return u.pathname.slice('/hierarchy/'.length).split('/').filter(function (s) {
                return s !== '';
            }).map(decodeURIComponent).join('.');
        } catch (e) {
            return '';
        }
    }

    function initNavItems(root) {
        root.querySelectorAll(':scope > li').forEach(function (li) {
            if (li.hasAttribute('data-pl-nav-ready')) {
                return;
            }
            var path = navPath(li);
            var link = li.querySelector(':scope > a');
            if (!path || !link) {
                return;
            }
            li.setAttribute('data-pl-nav-ready', '');
            var btn = document.createElement('button');
            btn.type = 'button';
            btn.className = 'pl-nav-twisty';
            btn.setAttribute('aria-expanded', 'false');
            btn.setAttribute('aria-label', 'Show what is in ' + path);
            var icon = document.createElement('i');
            icon.className = 'bi bi-chevron-right';
            icon.setAttribute('aria-hidden', 'true');
            btn.appendChild(icon);
            li.insertBefore(btn, link);
            btn.addEventListener('click', function () {
                toggleNav(li, btn, path);
            });
        });
    }

    function toggleNav(li, btn, path) {
        var sub = li.querySelector(':scope > ul');
        if (sub) {
            var open = btn.getAttribute('aria-expanded') !== 'true';
            sub.hidden = !open;
            btn.setAttribute('aria-expanded', open ? 'true' : 'false');
            return;
        }
        if (btn.disabled) {
            return;
        }
        btn.disabled = true;
        var holder = document.createElement('ul');
        li.appendChild(holder);
        var u = new URL('/nav/tree', window.location.href);
        u.searchParams.set('path', path);
        fetchFragment(u).then(function (html) {
            var next = swapFragment(holder, html, 'pl-nav-' + path);
            if (!next) {
                throw new Error('level not in the response');
            }
            initNavItems(next);
            btn.setAttribute('aria-expanded', 'true');
        }).catch(function () {
            if (holder.parentNode) {
                holder.parentNode.removeChild(holder);
            }
        }).then(function () {
            btn.disabled = false;
        });
    }

    document.querySelectorAll('[data-pl-navtree]').forEach(initNavItems);
    initGrid();
})();
