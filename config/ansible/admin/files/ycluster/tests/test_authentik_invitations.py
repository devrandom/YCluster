import unittest
from unittest import mock

from ycluster.utils import authentik_manager

EXPECTED_LINK = 'https://auth.example/if/flow/enrollment-entry/?itoken=tok'


class InvitationLinkTests(unittest.TestCase):
    def test_link_uses_entry_flow(self):
        self.assertEqual(
            authentik_manager._enrollment_link('https://auth.example', 'tok'),
            EXPECTED_LINK,
        )

    def test_invite_user_returns_entry_flow_link(self):
        api = mock.Mock()
        api.get.return_value = {'results': []}
        api.flow_pk.return_value = 'flow-pk'
        api.post.return_value = {'pk': 'tok'}
        with mock.patch.object(authentik_manager, 'AuthentikAPI',
                               return_value=api), \
                mock.patch.object(authentik_manager, '_link_base_url',
                                  return_value='https://auth.example'):
            url = authentik_manager.invite_user('new@example.com')
        self.assertEqual(url, EXPECTED_LINK)
        api.flow_pk.assert_called_once_with('enrollment-invitation')

    def test_outstanding_invitation_links_use_entry_flow(self):
        api = mock.Mock()
        api.get.return_value = {'results': [{
            'pk': 'tok',
            'name': 'invite-x',
            'expires': '2026-12-18T00:00:00Z',
            'fixed_data': {'email': 'x@example.com'},
        }]}
        with mock.patch.object(authentik_manager, 'AuthentikAPI',
                               return_value=api), \
                mock.patch.object(authentik_manager, '_link_base_url',
                                  return_value='https://auth.example'):
            rows = authentik_manager.invitations_data()
        self.assertEqual(rows[0]['url'], EXPECTED_LINK)


class InvitationProjectTests(unittest.TestCase):
    def test_matched_invitations_filters_by_email(self):
        api = mock.Mock()
        api.get.return_value = {'results': [
            {'fixed_data': {'email': 'a'}},
            {'fixed_data': {'email': 'b'}},
        ]}
        got = authentik_manager._matched_invitations(api, 'a')
        self.assertEqual(len(got), 1)
        self.assertEqual(got[0]['fixed_data']['email'], 'a')

    def test_result_messages(self):
        self.assertEqual(
            authentik_manager._invitation_project_result('user', 'proj', 2),
            "tagged 2 invitations for user with project 'proj'")
        self.assertEqual(
            authentik_manager._invitation_project_result('user', '', 1),
            'cleared project tag from 1 invitation for user')

    def test_set_requires_invitation(self):
        with mock.patch.object(authentik_manager, '_matched_invitations',
                               return_value=[]), \
                mock.patch.object(authentik_manager, 'AuthentikAPI',
                                  mock.Mock()):
            with self.assertRaisesRegex(RuntimeError, 'no outstanding'):
                authentik_manager.set_invitation_project('user', 'proj')
