# Microsoft 365 mail connector

`connector.m365_mail` is a Go SDK plugin that collects one Microsoft 365
mailbox folder through Microsoft Graph. The
[mail plugin page](https://docs.quivr.thevibecompany.co/plugins/m365-mail)
covers creating an instance and checking its output.

## App registration

Register an app in Microsoft Entra ID and record its directory and client IDs.
The app needs app-only `Mail.Read` access. To limit access to selected mailboxes,
assign the scoped Exchange Online `Application Mail.Read` role. Keep the
tenant-wide Entra grant unset when using a scoped Exchange role.

Deposit `client_id` and `client_secret` on the connector instance, or register
an RSA certificate on the app and deposit `client_id`, `certificate_pem` and
`private_key_pem`. Keep the private key with the instance credential.

## Develop and test

Run `go test ./...` from this directory. Tests exercise token exchange,
certificate assertions, message changes and attachment reads against fake
endpoints. The [manifest](quivr-plugin.yaml) defines the instance schema and
the `login_endpoint` and `graph_endpoint` pin settings used by the local stack.
