import React, { useState } from 'react';
import { createRoot } from 'react-dom/client';
import * as Arco from '@arco-design/web-react';
import * as Semi from '@douyinfe/semi-ui';
import * as Ant from 'antd';
import '@arco-design/web-react/dist/css/arco.css';
import ReactQuill from 'react-quill';
import 'react-quill/dist/quill.snow.css';
import { DndContext, closestCenter } from '@dnd-kit/core';
import { SortableContext, useSortable, arrayMove, verticalListSortingStrategy } from '@dnd-kit/sortable';
import { CSS } from '@dnd-kit/utilities';
import './style.css';

const params = new URLSearchParams(location.search);
const lib = params.get('lib') || 'arco';
const task = Number(params.get('task') || 1);
const C = { arco: Arco, semi: Semi, ant: Ant }[lib];
const tasks = ['虚拟下拉选择', '三级组织选择', '日期与日期范围', '表单校验', '弹窗与抽屉', '长表格', '瞬时消息', '常用控件', '富文本', '拖拽排序', '上传', '弹窗登录'];
const options = Array.from({ length: 650 }, (_, i) => ({ label: `客户 ${String(i + 1).padStart(4, '0')}`, value: String(i + 1) }));
const tree = [{ label: '华东区', title: '华东区', value: 'east', key: 'east', children: [{ label: '上海市', title: '上海市', value: 'shanghai', key: 'shanghai', children: [{ label: '浦东团队', title: '浦东团队', value: 'pudong', key: 'pudong' }] }] }];
const Result = ({ children }) => <section aria-label="操作结果" className="result">{children}</section>;
const Field = ({ name, children }) => <section className="field" data-testid={name}><h2>{name}</h2>{children}</section>;
// Keep the library component itself: Tooltip/Dropdown attach a React ref to it.
const B = C.Button;

function SelectTask() {
  const [single, setSingle] = useState(''), [multi, setMulti] = useState([]), [search, setSearch] = useState('');
  const select = (name, value, onChange, multiple, searchable) => {
    const props = { 'aria-label': name, placeholder: name, style: { width: 300 }, value, onChange };
    if (lib === 'arco') return <C.Select {...props} options={options} mode={multiple ? 'multiple' : undefined} showSearch={searchable} virtualListProps={{ height: 200 }} />;
    if (lib === 'semi') return <C.Select {...props} optionList={options} multiple={multiple} filter={searchable} virtualize={{ height: 200, itemSize: 32 }} />;
    return <C.Select {...props} options={options} mode={multiple ? 'multiple' : undefined} showSearch={searchable} optionFilterProp="label" virtual listHeight={200} />;
  };
  return <><Field name="单选客户">{select('单选客户', single, setSingle)}</Field><Field name="多选客户">{select('多选客户', multi, setMulti, true)}</Field><Field name="搜索客户">{select('搜索客户', search, setSearch, false, true)}</Field><Result>单选：{single}；多选：{multi.join(',')}；搜索：{search}</Result></>;
}
function TreeTask() {
  const [a, setA] = useState(''), [b, setB] = useState('');
  return <><Field name="级联组织"><C.Cascader aria-label="级联组织" placeholder="级联组织" style={{ width: 320 }} {...(lib === 'semi' ? { treeData: tree } : { options: tree })} onChange={v => setA(JSON.stringify(v))} /></Field><Field name="树形组织"><C.TreeSelect aria-label="树形组织" placeholder="树形组织" style={{ width: 320 }} treeData={tree} onChange={v => setB(JSON.stringify(v))} /></Field><Result>级联：{a}；树选：{b}</Result></>;
}
function DateTask() {
  const [a, setA] = useState(''), [b, setB] = useState('');
  return <><Field name="拜访日期"><C.DatePicker aria-label="拜访日期" placeholder="拜访日期" format={lib === 'semi' ? 'yyyy-MM-dd' : 'YYYY-MM-DD'} onChange={(v, text) => setA(lib === 'ant' ? text : String(v))} /></Field><Field name="投放范围">{lib === 'semi' ? <C.DatePicker type="dateRange" aria-label="投放范围" placeholder={['开始日期', '结束日期']} format="yyyy-MM-dd" onChange={v => setB(String(v))} /> : <C.DatePicker.RangePicker aria-label="投放范围" placeholder={['开始日期', '结束日期']} format="YYYY-MM-DD" onChange={(v, text) => setB(JSON.stringify(lib === 'ant' ? text : v))} />}</Field><Result>日期：{a}；范围：{b}</Result></>;
}
function FormTask() {
  const [saved, setSaved] = useState(false);
  if (lib === 'semi') return <><C.Form onSubmit={() => setSaved(true)} style={{ width: 400 }}><C.Form.Input field="email" label="邮箱" rules={[{ required: true, message: '邮箱不能为空' }, { type: 'email', message: '请输入有效邮箱地址' }]} /><C.Form.Input field="name" label="姓名" rules={[{ required: true, message: '请填写姓名' }]} /><B htmlType="submit">提交表单</B></C.Form><Result>{saved ? '表单提交成功' : '尚未提交'}</Result></>;
  return <><C.Form style={{ width: 420 }} onSubmit={lib === 'arco' ? () => setSaved(true) : undefined} onFinish={lib === 'ant' ? () => setSaved(true) : undefined}><C.Form.Item field="email" name="email" label="邮箱" rules={[{ required: true, message: '邮箱不能为空' }, { type: 'email', message: '请输入有效邮箱地址' }]}><C.Input /></C.Form.Item><C.Form.Item field="name" name="name" label="姓名" rules={[{ required: true, message: '请填写姓名' }]}><C.Input /></C.Form.Item><B htmlType="submit">提交表单</B></C.Form><Result>{saved ? '表单提交成功' : '尚未提交'}</Result></>;
}
function OverlayTask() {
  const [modal, setModal] = useState(false), [drawer, setDrawer] = useState(false), [value, setValue] = useState(''), [done, setDone] = useState('');
  const visible = on => lib === 'ant' ? { open: on } : { visible: on };
  const Drawer = lib === 'semi' ? C.SideSheet : C.Drawer;
  return <><B onClick={() => setModal(true)}>新建客户</B> <B onClick={() => setDrawer(true)}>打开详情抽屉</B><C.Modal title="新建客户弹窗" {...visible(modal)} onCancel={() => setModal(false)} onOk={() => { setDone('弹窗已保存：' + value); setModal(false); }} okText="保存客户" cancelText="取消"><C.Input aria-label="弹窗客户名" placeholder="弹窗客户名" value={value} onChange={v => setValue(lib === 'ant' ? v.target.value : v)} /></C.Modal><Drawer title="客户详情抽屉" {...visible(drawer)} onClose={() => setDrawer(false)} onCancel={() => setDrawer(false)} footer={<B onClick={() => { setDone('抽屉已保存：' + value); setDrawer(false); }}>保存详情</B>}><C.Input aria-label="抽屉备注" placeholder="抽屉备注" value={value} onChange={v => setValue(lib === 'ant' ? v.target.value : v)} /></Drawer><Result>{done}</Result></>;
}
function TableTask() {
  const [edited, setEdited] = useState(''), [page, setPage] = useState(1);
  const rows = Array.from({ length: 650 }, (_, i) => ({ key: String(i + 1), id: i + 1, customer: `客户记录 ${String(i + 1).padStart(4, '0')}`, note: '固定表头与横向滚动' }));
  const columns = [{ title: '记录', dataIndex: 'customer', width: 300 }, { title: '说明', dataIndex: 'note', width: 900 }, { title: '操作', dataIndex: 'id', width: 180, render: (_, row) => <B aria-label={`编辑 ${row.id}`} onClick={() => setEdited(String(row.id))}>编辑</B> }];
  const virtual = lib === 'arco' ? { virtualized: true } : lib === 'semi' ? { virtualized: { itemSize: 56 } } : { virtual: true };
  return <><Field name="客户长表格"><C.Table {...virtual} columns={columns} {...(lib === 'arco' ? { data: rows } : { dataSource: rows })} pagination={false} scroll={{ x: 1380, y: 320 }} rowKey="key" /></Field><Field name="分页记录"><C.Table columns={[{ title: '记录', dataIndex: 'customer' }]} {...(lib === 'arco' ? { data: rows.slice(0, 30) } : { dataSource: rows.slice(0, 30) })} pagination={{ current: page, pageSize: 10, total: 30, onChange: setPage }} onChange={p => p?.current && setPage(p.current)} /></Field><Result>已编辑：{edited}；当前页：{page}</Result></>;
}
function MessageTask() {
  const show = ok => {
    const content = ok ? '客户保存成功' : '客户保存失败：余额不足';
    if (lib === 'arco') C.Message[ok ? 'success' : 'error']({ content, duration: 2200 });
    if (lib === 'semi') C.Toast[ok ? 'success' : 'error']({ content, duration: 2.2 });
    if (lib === 'ant') C.message[ok ? 'success' : 'error'](content, 2.2);
  };
  return <><B onClick={() => show(true)}>保存并提示</B> <B onClick={() => show(false)}>失败并提示</B><p>消息 2.2 秒后消失，任务要求从动作反馈读到结果。</p></>;
}
function ControlsTask() {
  const [tab, setTab] = useState('a');
  const menu = lib === 'ant' ? { menu: { items: [{ key: 'export', label: '导出', children: [{ key: 'csv', label: '导出 CSV' }] }] } } : { ...(lib === 'arco' ? { droplist: <C.Menu><C.Menu.SubMenu key="export" title="导出"><C.Menu.Item key="csv">导出 CSV</C.Menu.Item></C.Menu.SubMenu></C.Menu> } : { render: <C.Dropdown.Menu><C.Dropdown position="rightTop" render={<C.Dropdown.Menu><C.Dropdown.Item>导出 CSV</C.Dropdown.Item></C.Dropdown.Menu>}><C.Dropdown.Item>导出</C.Dropdown.Item></C.Dropdown></C.Dropdown.Menu> }) };
  return <><Field name="常用设置"><label>启用投放 <C.Switch aria-label="启用投放" /></label><C.Checkbox>接受协议</C.Checkbox><C.Radio.Group type="button" options={['自动', '手动']} defaultValue="自动" /><C.InputNumber aria-label="预算" placeholder="预算" defaultValue={10} /><C.Slider aria-label="比例" defaultValue={20} style={{ width: 280 }} /></Field><C.Tabs activeKey={tab} onChange={setTab} {...(lib === 'ant' ? { items: [{ key: 'a', label: '概览', children: '概览内容' }, { key: 'b', label: '报表', children: '报表内容' }] } : {})}>{lib !== 'ant' && [<C.Tabs.TabPane tab="概览" title="概览" itemKey="a" key="a">概览内容</C.Tabs.TabPane>, <C.Tabs.TabPane tab="报表" title="报表" itemKey="b" key="b">报表内容</C.Tabs.TabPane>]}</C.Tabs><C.Dropdown {...menu} trigger={lib === 'ant' ? ['hover'] : 'hover'}><B>更多操作</B></C.Dropdown> <C.Tooltip content="预算按日结算" title="预算按日结算"><B>预算说明</B></C.Tooltip></>;
}
function RichTask() {
  const [value, setValue] = useState('');
  return <><p>在 Quill 中输入方案，将标题加粗，添加项目列表。</p><ReactQuill value={value} onChange={setValue} modules={{ toolbar: [['bold'], [{ list: 'bullet' }]] }} /><Result>文档 HTML：{value}</Result></>;
}
function SortItem({ id }) {
  const { attributes, listeners, setNodeRef, transform, transition } = useSortable({ id });
  return <button ref={setNodeRef} {...attributes} {...listeners} style={{ transform: CSS.Transform.toString(transform), transition }} className="sortable">{id}</button>;
}
function DragTask() {
  const [items, setItems] = useState(['任务甲', '任务乙', '任务丙']);
  return <DndContext collisionDetection={closestCenter} onDragEnd={({ active, over }) => { if (over && over.id !== active.id) setItems(a => arrayMove(a, a.indexOf(active.id), a.indexOf(over.id))); }}><SortableContext items={items} strategy={verticalListSortingStrategy}>{items.map(id => <SortItem key={id} id={id} />)}</SortableContext><Result>顺序：{items.join(' → ')}</Result></DndContext>;
}
function UploadTask() {
  const [done, setDone] = useState('');
  const customRequest = ({ file, onProgress, onSuccess }) => { onProgress({ percent: 0 }); setTimeout(() => onProgress({ percent: 25 }), 100); setTimeout(() => { onProgress({ percent: 100 }); onSuccess({ ok: true }); setDone(file.name); }, 1200); };
  return <><C.Upload action="/upload" customRequest={customRequest} onChange={x => x?.file?.status === 'done' && setDone(x.file.name)}><B>上传文件</B></C.Upload><C.Upload.Dragger action="/upload" customRequest={customRequest}><p>将文件拖到这里</p></C.Upload.Dragger><Result>上传完成：{done}</Result></>;
}
function LoginTask() {
  const [user, setUser] = useState('未登录');
  React.useEffect(() => { const onMessage = e => { if (e.origin === location.origin && e.data?.type === 'authorized') setUser('已登录：测试用户'); }; addEventListener('message', onMessage); return () => removeEventListener('message', onMessage); }, []);
  return <><B onClick={() => window.open('/authorize.html', 'authorize', 'width=600,height=500')}>公司账号登录</B><Result>{user}</Result></>;
}
const components = [SelectTask, TreeTask, DateTask, FormTask, OverlayTask, TableTask, MessageTask, ControlsTask, RichTask, DragTask, UploadTask, LoginTask];
const Task = components[task - 1];
document.title = `${lib} · ${tasks[task - 1]} · Argo dogfood`;
createRoot(document.getElementById('root')).render(<main><header><h1>{lib} · {tasks[task - 1]}</h1><p>真实组件库 · 所有操作经 loomd browser CLI</p></header><nav>{tasks.map((name, i) => <a key={name} href={`?lib=${lib}&task=${i + 1}`}>{i + 1}. {name}</a>)}</nav><article><Task /></article></main>);
