// Run from the repo root with a built CLI, Node, sharp and ImageMagick 7.
const {execFileSync: run} = require('node:child_process')
const {mkdtempSync, rmSync} = require('node:fs')
const {tmpdir} = require('node:os')
const {join} = require('node:path')
const sharp = require('sharp')

const transcript = run('./fusion', ['demo'], {encoding:'utf8'}).trim().split('\n')
const marks = transcript.map((s,i)=>/^\d+\. |^Passed\./.test(s) ? i : -1).filter(i=>i>=0)
if (marks.length !== 4) throw Error('Unexpected demo transcript')
const frames = []
const dir = mkdtempSync(join(tmpdir(), 'fusion-'))
const mint = '#67efcb', white = '#eff5ff', grey = '#acbada', blue = '#88baff'
const esc = s => s.replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('>','&gt;')

async function frame(phase, cmd, lines, delay) {
  const progress = ['Create', 'Rename', 'Revert', 'Protect'].map((title,i) =>
    `<rect x="${40+i*264}" y="438" width="246" height="4" rx="2" fill="${i<=phase?mint:'#2a3952'}"/>
     <text x="${40+i*264}" y="479" font-size="19" fill="${i===phase?mint:grey}">0${i+1}  ${title}</text>`).join('')
  const output = lines.flatMap(s=>s.length > 73 ? s.replace(/(.{1,70}) (.*)/,'$1\n$2').split('\n'):[s])
  const body = output.map((s,i)=>{
    const color = /^(Verified|Passed|No schema|Migration committed|Rolled back)/.test(s) ? mint :
      /^\d+\. /.test(s) ? white : /^[+~]/.test(s) ? blue : grey
    return `<text xml:space="preserve" x="44" y="${157+i*32}" fill="${color}">${esc(s)}</text>`
  }).join('')
  const svg = `<svg width="1120" height="510" xmlns="http://www.w3.org/2000/svg">
    <rect width="1120" height="510" fill="#0b1220" rx="22"/>
    <g font-family="DejaVu Sans Mono" font-size="22">
      <circle cx="45" cy="34" r="7" fill="#fa797a"/><circle cx="69" cy="34" r="7" fill="#ffc66d"/>
      <circle cx="93" cy="34" r="7" fill="${mint}"/>
      <text x="560" y="41" text-anchor="middle" fill="${grey}" font-size="19">fusion  /  SQLite</text>
      <path d="M0 68 H1120" stroke="#23324b"/>
      <text x="44" y="114" fill="${mint}">$ <tspan font-weight="bold" fill="${white}">${cmd}</tspan></text>
      <rect x="${72+13.25*cmd.length}" y="95" width="11" height="23" fill="${mint}"/>
      ${body}${progress}
    </g>
  </svg>`
  const f = join(dir, frames.length+'.png')
  await sharp(Buffer.from(svg)).png().toFile(f)
  frames.push('-delay', String(delay), f)
}

async function render(){
  const command='./fusion demo'
  for(let i=0;i<command.length;i+=2) await frame(0,command.slice(0,i),[],9)
  for(let i=0;i<4;i++){
    const block = transcript.slice(marks[i],marks[i+1])
    for(let j=1;j<=block.length;j++){
      await frame(i,command,block.slice(0,j),j===block.length?(i===3?280:180):20)
    }
  }
  run('magick',[...frames,'-loop','0','-layers','Optimize','docs/fusion.gif'])
}
render().finally(()=>rmSync(dir,{recursive:true,force:true}))
