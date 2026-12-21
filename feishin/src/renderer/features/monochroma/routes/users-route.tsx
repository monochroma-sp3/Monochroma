import { closeAllModals, openModal } from '@mantine/modals';
import { FormEvent, useCallback, useEffect, useState } from 'react';
import { RiDeleteBinLine } from 'react-icons/ri';
import { Navigate } from 'react-router';

import { ndApiClient } from '/@/renderer/api/navidrome/navidrome-api';
import { AnimatedPage } from '/@/renderer/features/shared/components/animated-page';
import { AppRoute } from '/@/renderer/router/routes';
import { useCurrentServerWithCredential, useIsAdmin } from '/@/renderer/store';
import { ActionIcon } from '/@/shared/components/action-icon/action-icon';
import { Badge } from '/@/shared/components/badge/badge';
import { Button } from '/@/shared/components/button/button';
import { Center } from '/@/shared/components/center/center';
import { Group } from '/@/shared/components/group/group';
import { ConfirmModal } from '/@/shared/components/modal/modal';
import { PasswordInput } from '/@/shared/components/password-input/password-input';
import { ScrollArea } from '/@/shared/components/scroll-area/scroll-area';
import { Stack } from '/@/shared/components/stack/stack';
import { Switch } from '/@/shared/components/switch/switch';
import { Table } from '/@/shared/components/table/table';
import { TextInput } from '/@/shared/components/text-input/text-input';
import { Text } from '/@/shared/components/text/text';
import { toast } from '/@/shared/components/toast/toast';
import { Tooltip } from '/@/shared/components/tooltip/tooltip';

// Same rule as the sign-up form of Navidrome's own UI.
const USERNAME_RE = /^\w+$/;

const capitalize = (s: string) => (s ? s.charAt(0).toUpperCase() + s.slice(1) : s);

type UserRow = {
    id: string;
    isAdmin: boolean;
    lastAccessAt?: null | string;
    name: string;
    userName: string;
};

const formatDate = (value?: null | string) => {
    if (!value) return 'Never';
    const d = new Date(value);
    // Navidrome reports "never" as the zero time (year 1).
    if (Number.isNaN(d.getTime()) || d.getFullYear() < 2000) return 'Never';
    return d.toLocaleString();
};

// Admin-only page to create, list and delete accounts. Public self-registration
// is disabled, so this (or Navidrome's /app) is the only way to manage users.
// It uses Navidrome's native /api/user endpoints, which the server itself
// restricts to admins; hiding the page for non-admins is only cosmetic.
const UsersRoute = () => {
    const { isAdmin, userId } = useIsAdmin();
    const server = useCurrentServerWithCredential();

    const [userName, setUserName] = useState('');
    const [password, setPassword] = useState('');
    const [confirm, setConfirm] = useState('');
    const [makeAdmin, setMakeAdmin] = useState(false);
    const [submitting, setSubmitting] = useState(false);
    const [errors, setErrors] = useState<{ confirm?: string; userName?: string }>({});

    const [users, setUsers] = useState<UserRow[]>([]);
    const [loadingUsers, setLoadingUsers] = useState(true);

    const loadUsers = useCallback(async () => {
        setLoadingUsers(true);
        try {
            const res = await ndApiClient({ server }).getUserList({
                query: { _order: 'ASC', _sort: 'name' },
            });
            if (res.status !== 200) {
                throw new Error(`Server error (${res.status})`);
            }
            setUsers(res.body.data as UserRow[]);
        } catch (err) {
            toast.error({
                message: err instanceof Error ? err.message : String(err),
                title: 'Could not load the accounts',
            });
        } finally {
            setLoadingUsers(false);
        }
    }, [server]);

    useEffect(() => {
        if (isAdmin) loadUsers();
    }, [isAdmin, loadUsers]);

    if (!isAdmin) {
        return <Navigate replace to={AppRoute.HOME} />;
    }

    const validate = () => {
        const next: typeof errors = {};
        if (!USERNAME_RE.test(userName)) {
            next.userName = 'Use only letters, numbers and underscores';
        }
        if (password !== confirm) {
            next.confirm = 'Passwords do not match';
        }
        setErrors(next);
        return Object.keys(next).length === 0;
    };

    const handleSubmit = async (e: FormEvent) => {
        e.preventDefault();
        if (!validate()) return;

        setSubmitting(true);
        try {
            const res = await ndApiClient({ server }).createUser({
                body: {
                    isAdmin: makeAdmin,
                    name: capitalize(userName),
                    password,
                    userName,
                },
            });

            if (res.status === 200) {
                toast.success({ message: `Account "${userName}" created` });
                setUserName('');
                setPassword('');
                setConfirm('');
                setMakeAdmin(false);
                setErrors({});
                loadUsers();
                return;
            }

            if (res.status === 400) {
                const fieldErrors = res.body.data?.errors ?? {};
                if (fieldErrors.userName === 'ra.validation.unique') {
                    setErrors({ userName: 'This username is already taken' });
                    return;
                }
                throw new Error(Object.values(fieldErrors).join(', ') || 'Invalid data');
            }

            if (res.status === 403) {
                throw new Error('Only admins can create accounts');
            }

            throw new Error(`Server error (${res.status})`);
        } catch (err) {
            toast.error({
                message: err instanceof Error ? err.message : String(err),
                title: 'Could not create the account',
            });
        } finally {
            setSubmitting(false);
        }
    };

    const deleteUser = async (user: UserRow) => {
        closeAllModals();
        try {
            const res = await ndApiClient({ server }).deleteUser({ params: { id: user.id } });
            if (res.status !== 200) {
                throw new Error(
                    res.status === 403
                        ? 'Only admins can delete accounts'
                        : `Server error (${res.status})`,
                );
            }
            toast.success({ message: `Account "${user.userName}" deleted` });
            setUsers((prev) => prev.filter((u) => u.id !== user.id));
        } catch (err) {
            toast.error({
                message: err instanceof Error ? err.message : String(err),
                title: 'Could not delete the account',
            });
        }
    };

    const confirmDelete = (user: UserRow) => {
        openModal({
            children: (
                <ConfirmModal
                    labels={{ cancel: 'Cancel', confirm: 'Delete' }}
                    onConfirm={() => deleteUser(user)}
                >
                    <Text>
                        Delete the account &quot;{user.userName}&quot;? Its playlists, favourites
                        and play history are removed too. This cannot be undone.
                    </Text>
                </ConfirmModal>
            ),
            title: 'Delete account',
        });
    };

    const canSubmit = Boolean(userName && password && confirm) && !submitting;

    return (
        <AnimatedPage>
            <ScrollArea style={{ height: '100%', width: '100%' }}>
                <Center style={{ padding: '2rem 1rem', width: '100%' }}>
                    <Stack gap={48} style={{ maxWidth: 720, width: '100%' }}>
                        <form onSubmit={handleSubmit} style={{ maxWidth: 420, width: '100%' }}>
                            <Stack gap="lg">
                                <Stack gap={4}>
                                    <Text fw={700} style={{ fontSize: '1.6rem' }}>
                                        Create Account
                                    </Text>
                                    <Text variant="secondary">
                                        Add a new user to this Monochroma instance. Share the
                                        username and password with them: they can change the
                                        password after logging in.
                                    </Text>
                                </Stack>

                                <TextInput
                                    autoComplete="off"
                                    error={errors.userName}
                                    label="Username"
                                    onChange={(e) => setUserName(e.currentTarget.value.trim())}
                                    required
                                    spellCheck={false}
                                    value={userName}
                                />
                                <PasswordInput
                                    autoComplete="new-password"
                                    label="Password"
                                    onChange={(e) => setPassword(e.currentTarget.value)}
                                    required
                                    value={password}
                                />
                                <PasswordInput
                                    autoComplete="new-password"
                                    error={errors.confirm}
                                    label="Confirm password"
                                    onChange={(e) => setConfirm(e.currentTarget.value)}
                                    required
                                    value={confirm}
                                />
                                <Switch
                                    checked={makeAdmin}
                                    label="Administrator (can create accounts and manage the server)"
                                    onChange={(e) => setMakeAdmin(e.currentTarget.checked)}
                                />

                                <Button
                                    disabled={!canSubmit}
                                    loading={submitting}
                                    type="submit"
                                    variant="filled"
                                >
                                    Create account
                                </Button>
                            </Stack>
                        </form>

                        <Stack gap="md">
                            <Text fw={700} style={{ fontSize: '1.3rem' }}>
                                Accounts{!loadingUsers && ` (${users.length})`}
                            </Text>
                            {loadingUsers ? (
                                <Text variant="secondary">Loading…</Text>
                            ) : (
                                <Table highlightOnHover>
                                    <Table.Thead>
                                        <Table.Tr>
                                            <Table.Th>Username</Table.Th>
                                            <Table.Th>Name</Table.Th>
                                            <Table.Th>Last access</Table.Th>
                                            <Table.Th />
                                        </Table.Tr>
                                    </Table.Thead>
                                    <Table.Tbody>
                                        {users.map((user) => {
                                            const isSelf = user.id === userId;
                                            return (
                                                <Table.Tr key={user.id}>
                                                    <Table.Td>
                                                        <Group gap="xs" wrap="nowrap">
                                                            <Text>{user.userName}</Text>
                                                            {user.isAdmin && (
                                                                <Badge size="sm">Admin</Badge>
                                                            )}
                                                            {isSelf && (
                                                                <Badge size="sm" variant="light">
                                                                    You
                                                                </Badge>
                                                            )}
                                                        </Group>
                                                    </Table.Td>
                                                    <Table.Td>{user.name}</Table.Td>
                                                    <Table.Td>
                                                        {formatDate(user.lastAccessAt)}
                                                    </Table.Td>
                                                    <Table.Td style={{ textAlign: 'right' }}>
                                                        <Tooltip
                                                            label={
                                                                isSelf
                                                                    ? "You can't delete your own account"
                                                                    : 'Delete account'
                                                            }
                                                        >
                                                            <ActionIcon
                                                                aria-label={`Delete ${user.userName}`}
                                                                disabled={isSelf}
                                                                onClick={() => confirmDelete(user)}
                                                                variant="subtle"
                                                            >
                                                                <RiDeleteBinLine />
                                                            </ActionIcon>
                                                        </Tooltip>
                                                    </Table.Td>
                                                </Table.Tr>
                                            );
                                        })}
                                    </Table.Tbody>
                                </Table>
                            )}
                        </Stack>
                    </Stack>
                </Center>
            </ScrollArea>
        </AnimatedPage>
    );
};

export default UsersRoute;
