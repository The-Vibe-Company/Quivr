export function PluginSettings({ plugin }) {
  function SettingsTable({ settings }) {
    return (
      <div className="overflow-x-auto">
        <table>
          <thead>
            <tr>
              <th scope="col">Key</th>
              <th scope="col">Type</th>
              <th scope="col">Default</th>
              <th scope="col">Required</th>
            </tr>
          </thead>
          <tbody>
            {settings.map((setting) => (
              <tr key={setting.key}>
                <td><code>{setting.key}</code></td>
                <td>
                  {setting.type}
                  {setting.allowedValues?.map((value) => (
                    <div key={JSON.stringify(value)}><code>{JSON.stringify(value)}</code></div>
                  ))}
                </td>
                <td>{"default" in setting ? <code>{JSON.stringify(setting.default)}</code> : "—"}</td>
                <td>
                  {setting.required ? "Yes" : setting.requiredWhen?.map((condition) => (
                    <div key={JSON.stringify(condition)}>
                      When <code>{condition.key}</code> is <code>{JSON.stringify(condition.value)}</code>
                    </div>
                  )) ?? "No"}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    );
  }

  const hasFields = plugin.settings.length || plugin.sources.some((source) => source.settings.length);
  return (
    <>
      {hasFields ? (
        <p>The tables show defaults declared in the manifest. A nested key is required within its parent object.</p>
      ) : null}
      {plugin.settings.length ? (
        <>
          <h3>Plugin pin</h3>
          <SettingsTable settings={plugin.settings} />
        </>
      ) : <p>This plugin has no pin settings.</p>}
      {plugin.sources.map((source) => (
        <section key={source.kind}>
          <h3>Source instance <code>{source.kind}</code></h3>
          {source.settings.length ? <SettingsTable settings={source.settings} /> : <p>No instance settings.</p>}
          {source.intervalSeconds != null ? <p>Default poll interval is {source.intervalSeconds} seconds.</p> : null}
        </section>
      ))}
      {plugin.secrets.length ? (
        <p>Plugin environment secrets {plugin.secrets.map((name) => <code className="mx-1" key={name}>{name}</code>)}</p>
      ) : null}
    </>
  );
}
