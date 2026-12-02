"""Tests for roster rows and IdP-admin detection in authentik_manager."""

import unittest
from unittest import mock

from ycluster.utils import authentik_manager


USER = {
    'pk': 7,
    'username': 'alice@x',
    'email': 'alice@x',
    'name': 'Alice',
    'type': 'internal',
    'is_active': True,
    'last_login': None,
    'date_joined': '2026-01-02T03:04:05Z',
    'is_superuser': False,
    'groups_obj': [{'name': 'ycluster-admins'}],
    'attributes': {'project_name': 'demo'},
}


class UsersDataTests(unittest.TestCase):
    def rows(self, users=None, link_error=False):
        api = mock.Mock()
        api.get.return_value = {'results': users if users is not None else [USER]}
        link = (mock.patch.object(authentik_manager, '_link_base_url',
                                  side_effect=RuntimeError('no domain'))
                if link_error else
                mock.patch.object(authentik_manager, '_link_base_url',
                                  return_value='https://auth.example.test'))
        with mock.patch.object(authentik_manager, 'AuthentikAPI',
                               return_value=api), link:
            return authentik_manager.users_data()

    def test_admin_url_uses_external_auth_domain_and_pk(self):
        row = self.rows()[0]
        self.assertEqual(
            row['admin_url'],
            'https://auth.example.test/if/admin/#/identity/users/7')

    def test_no_external_domain_leaves_admin_url_empty(self):
        self.assertEqual(self.rows(link_error=True)[0]['admin_url'], '')

    def test_service_accounts_excluded(self):
        service = dict(USER, pk=9, type='service_account')
        self.assertEqual(self.rows(users=[service]), [])


class IsIdpAdminTests(unittest.TestCase):
    def test_superuser_flag_is_reported(self):
        api = mock.Mock()
        api.get.return_value = {'results': [{'is_superuser': True}]}
        with mock.patch.object(authentik_manager, 'AuthentikAPI',
                               return_value=api):
            self.assertTrue(authentik_manager.is_idp_admin('alice@x'))

    def test_missing_account_is_not_idp_admin(self):
        api = mock.Mock()
        api.get.return_value = {'results': []}
        with mock.patch.object(authentik_manager, 'AuthentikAPI',
                               return_value=api):
            self.assertFalse(authentik_manager.is_idp_admin('ghost@x'))

    def test_blank_email_skips_the_api(self):
        with mock.patch.object(authentik_manager, 'AuthentikAPI') as ctor:
            self.assertFalse(authentik_manager.is_idp_admin(None))
        ctor.assert_not_called()


if __name__ == '__main__':
    unittest.main()
