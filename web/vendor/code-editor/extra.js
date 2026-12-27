import { StreamLanguage } from '@codemirror/language';
import { csharp, dart, kotlin, objectiveC, objectiveCpp, scala } from '@codemirror/legacy-modes/mode/clike';
import { toml } from '@codemirror/legacy-modes/mode/toml';
import { shell } from '@codemirror/legacy-modes/mode/shell';
import { swift } from '@codemirror/legacy-modes/mode/swift';
import { ruby } from '@codemirror/legacy-modes/mode/ruby';
import { lua } from '@codemirror/legacy-modes/mode/lua';
import { dockerFile } from '@codemirror/legacy-modes/mode/dockerfile';
import { properties } from '@codemirror/legacy-modes/mode/properties';
import { diff } from '@codemirror/legacy-modes/mode/diff';
import { protobuf } from '@codemirror/legacy-modes/mode/protobuf';
import { xml } from '@codemirror/legacy-modes/mode/xml';
import { powerShell } from '@codemirror/legacy-modes/mode/powershell';

const modes = { csharp, dart, kotlin, objectiveC, objectiveCpp, scala, toml, shell, swift, ruby, lua, dockerFile, properties, diff, protobuf, xml, powerShell };
export const legacyLanguage = name => StreamLanguage.define(modes[name]);
