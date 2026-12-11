# Provider documentation

- [KPN](kpn.md)

## Telia (LT)

The `telialt` profile carries IPTV on VLAN 6 with DHCP. It routes `10.0.0.0/8` and `85.206.131.0/24` through the IPTV router with the `nat-destinations` policy.

## DHCP route policies

`wan.dhcpRoutes` selects the routes a DHCP lease installs.

- `no-default` installs the classless static routes of the lease except `0.0.0.0/0`.
- `allow-default` also installs `0.0.0.0/0`, from the classless static routes or from the Router option.
- `nat-destinations` matches `allow-default` when the lease carries classless static routes. With a Router option alone it sends only `wan.natDestinations` through that router. With an empty `wan.natDestinations` it installs `0.0.0.0/0`.
- `none` installs nothing from the lease.
