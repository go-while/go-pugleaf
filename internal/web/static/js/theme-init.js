// Sets data-bs-theme before the page paints (plan web-redesign). Loaded synchronously in <head>.
// Stored choice: localStorage "pugleaf.theme" = light | dark | auto (default: auto, follows the system).
(function () {
    var pref = 'auto';
    try {
        pref = localStorage.getItem('pugleaf.theme') || 'auto';
    } catch (e) { /* storage blocked: auto */ }
    if (pref !== 'light' && pref !== 'dark') {
        pref = 'auto';
    }
    var dark = pref === 'dark' ||
        (pref === 'auto' && !!window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches);
    var root = document.documentElement;
    root.setAttribute('data-bs-theme', dark ? 'dark' : 'light');
    root.setAttribute('data-pl-theme', pref);
})();
