// go-pugleaf shell behaviour (plan web-redesign): theme toggle, account menu, "/" focuses the
// search, Escape closes the mobile sidebar, and pane splitters. Every page works without it.
(function () {
    'use strict';

    var THEME_KEY = 'pugleaf.theme';
    var THEMES = ['auto', 'light', 'dark', '386'];
    var THEME_ICON = { auto: 'bi-circle-half', light: 'bi-sun', dark: 'bi-moon-stars', '386': 'bi-terminal' };
    var root = document.documentElement;
    var media = window.matchMedia ? window.matchMedia('(prefers-color-scheme: dark)') : null;

    function storageGet(key) {
        try { return localStorage.getItem(key); } catch (e) { return null; }
    }
    function storageSet(key, value) {
        try { localStorage.setItem(key, value); } catch (e) { /* storage blocked */ }
    }

    // Theme
    function currentPref() {
        var p = root.getAttribute('data-pl-theme');
        return THEMES.indexOf(p) >= 0 ? p : 'auto';
    }
    function applyTheme(pref) {
        var dark = pref === 'dark' || (pref === 'auto' && !!media && media.matches);
        root.setAttribute('data-bs-theme', dark ? 'dark' : 'light');
        root.setAttribute('data-pl-theme', pref);
        var label = 'Theme: ' + pref;
        document.querySelectorAll('[data-pl-theme-toggle]').forEach(function (btn) {
            btn.setAttribute('title', label);
            btn.setAttribute('aria-label', label);
            var icon = btn.querySelector('.bi');
            if (icon) {
                icon.className = 'bi ' + THEME_ICON[pref];
            }
        });
    }
    document.addEventListener('click', function (ev) {
        var btn = ev.target.closest('[data-pl-theme-toggle]');
        if (!btn) {
            return;
        }
        var next = THEMES[(THEMES.indexOf(currentPref()) + 1) % THEMES.length];
        storageSet(THEME_KEY, next);
        applyTheme(next);
    });
    if (media) {
        var onSystemChange = function () {
            if (currentPref() === 'auto') {
                applyTheme('auto');
            }
        };
        if (media.addEventListener) {
            media.addEventListener('change', onSystemChange);
        } else if (media.addListener) {
            media.addListener(onSystemChange);
        }
    }
    applyTheme(currentPref());

    // Menus (<details class="pl-menu">): close on a click outside and on Escape
    function closeMenus(except) {
        document.querySelectorAll('details.pl-menu[open]').forEach(function (d) {
            if (d !== except) {
                d.removeAttribute('open');
            }
        });
    }
    document.addEventListener('click', function (ev) {
        closeMenus(ev.target.closest('details.pl-menu'));
    });

    function isTyping(el) {
        if (!el) {
            return false;
        }
        var tag = el.tagName;
        return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable;
    }

    document.addEventListener('keydown', function (ev) {
        if (ev.key === 'Escape') {
            closeMenus(null);
            var nav = document.getElementById('pl-nav-toggle');
            if (nav && nav.checked) {
                nav.checked = false;
            }
            return;
        }
        if (ev.key === '/' && !ev.ctrlKey && !ev.metaKey && !ev.altKey && !isTyping(ev.target)) {
            var search = document.querySelector('[data-pl-search]');
            if (search) {
                ev.preventDefault();
                search.focus();
                search.select();
            }
        }
    });

    // Splitters: <div data-pl-splitter="--pl-list-h" data-pl-orient="y" role="separator"
    // tabindex="0"> inside a [data-pl-split-root]. Dragging or the arrow keys set the CSS
    // variable (a length in px) on the root; the value is remembered per variable.
    var SPLIT_MIN = 120;
    function splitBounds(splitRoot, vertical) {
        var r = splitRoot.getBoundingClientRect();
        return { start: vertical ? r.top : r.left, size: vertical ? r.height : r.width };
    }
    function setSplit(splitRoot, name, px, vertical) {
        var b = splitBounds(splitRoot, vertical);
        var max = Math.max(SPLIT_MIN, b.size - SPLIT_MIN);
        var v = Math.round(Math.min(Math.max(px, SPLIT_MIN), max));
        splitRoot.style.setProperty(name, v + 'px');
        return v;
    }
    document.querySelectorAll('[data-pl-splitter]').forEach(function (bar) {
        var name = bar.getAttribute('data-pl-splitter');
        var splitRoot = bar.closest('[data-pl-split-root]');
        if (!name || name.indexOf('--') !== 0 || !splitRoot) {
            return;
        }
        var vertical = bar.getAttribute('data-pl-orient') !== 'x';
        var key = 'pugleaf.split.' + name;
        var saved = parseInt(storageGet(key) || '', 10);
        if (saved > 0) {
            setSplit(splitRoot, name, saved, vertical);
        }
        var dragging = false;
        bar.addEventListener('pointerdown', function (ev) {
            dragging = true;
            bar.setPointerCapture(ev.pointerId);
            ev.preventDefault();
        });
        bar.addEventListener('pointermove', function (ev) {
            if (!dragging) {
                return;
            }
            var b = splitBounds(splitRoot, vertical);
            setSplit(splitRoot, name, (vertical ? ev.clientY : ev.clientX) - b.start, vertical);
        });
        var stop = function (ev) {
            if (!dragging) {
                return;
            }
            dragging = false;
            if (bar.hasPointerCapture(ev.pointerId)) {
                bar.releasePointerCapture(ev.pointerId);
            }
            var v = parseInt(splitRoot.style.getPropertyValue(name), 10);
            if (v > 0) {
                storageSet(key, String(v));
            }
        };
        bar.addEventListener('pointerup', stop);
        bar.addEventListener('pointercancel', stop);
        bar.addEventListener('keydown', function (ev) {
            var dec = vertical ? 'ArrowUp' : 'ArrowLeft';
            var inc = vertical ? 'ArrowDown' : 'ArrowRight';
            if (ev.key !== dec && ev.key !== inc) {
                return;
            }
            ev.preventDefault();
            var cur = parseInt(splitRoot.style.getPropertyValue(name), 10);
            if (!(cur > 0)) {
                var before = bar.previousElementSibling; // the pane the variable sizes
                var r = before ? before.getBoundingClientRect() : null;
                cur = r ? (vertical ? r.height : r.width) : SPLIT_MIN;
            }
            var v = setSplit(splitRoot, name, cur + (ev.key === inc ? 32 : -32), vertical);
            storageSet(key, String(v));
        });
    });
})();
