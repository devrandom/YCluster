"""Every YCluster web page warns when the browser has JavaScript disabled.

Both surfaces (the user-facing app and the admin app) fetch their data
client-side, so a browser with JS off renders an empty shell. Each page must
carry a <noscript> warning: the Flask-rendered templates via the shared
partial, the static admin index.html inline.
"""

import os
import unittest
from unittest import mock

import app as appmod

_HERE = os.path.dirname(os.path.abspath(__file__))       # .../admin/files/tests
_FILES = os.path.dirname(_HERE)                          # .../admin/files
_TEMPLATES = os.path.join(_FILES, "templates")
_WARNING = 'JavaScript is disabled.'

# Page routes of the user-facing app and the admin app.
PAGE_ROUTES = (
    '/',
    '/status',
    '/admin/utilization',
    '/admin/inventory',
    '/admin/resources',
    '/admin/model-usage',
    '/admin/vm-schedule',
    '/admin/vm-usage',
    '/admin/users',
    '/admin/projects',
    '/admin/settings',
    '/admin/settings/api-keys',
)


class NoscriptWarningTests(unittest.TestCase):
    def test_every_page_template_includes_the_warning(self):
        pages = sorted(
            name for name in os.listdir(_TEMPLATES)
            if name.endswith('.html') and not name.startswith('_'))
        self.assertTrue(pages)
        for name in pages:
            with open(os.path.join(_TEMPLATES, name), encoding='utf-8') as fh:
                src = fh.read()
            self.assertIn("{% include '_noscript.html' %}", src, name)

    def test_static_admin_index_carries_the_warning_inline(self):
        with open(os.path.join(_FILES, 'index.html'), encoding='utf-8') as fh:
            src = fh.read()
        self.assertIn('<noscript>', src)
        self.assertIn(_WARNING, src)

    def test_rendered_pages_show_the_warning_without_js(self):
        http = appmod.app.test_client()
        # The landing page's domain lookup reaches etcd; fall back to the
        # request host instead (what a dev/force-local install does).
        with mock.patch.object(appmod, 'get_etcd_client',
                               side_effect=RuntimeError('no etcd')):
            for path in PAGE_ROUTES:
                response = http.get(path)
                self.assertEqual(response.status_code, 200, path)
                body = response.get_data(as_text=True)
                self.assertIn('<noscript>', body, path)
                self.assertIn(_WARNING, body, path)


if __name__ == '__main__':
    unittest.main()
